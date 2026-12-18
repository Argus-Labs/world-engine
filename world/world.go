package world

import (
	"fmt"
	"log/slog"
	"reflect"
	"time"
)

// DefaultTickRate is the fixed tick rate used when Options.TickRate is omitted.
const DefaultTickRate = 20

// MaxTickRate is the greatest tick rate a world can have: a tick every nanosecond.
const MaxTickRate = int(time.Second)

// TickInterval returns the fixed interval of a tick at rate ticks per second, zero meaning
// DefaultTickRate. A rate that is negative or above MaxTickRate is an error that wraps
// [ErrInvalidTickRate].
func TickInterval(rate int) (time.Duration, error) {
	switch {
	case rate == 0:
		rate = DefaultTickRate
	case rate < 0 || rate > MaxTickRate:
		return 0, errorf(ErrInvalidTickRate, "%d ticks a second: want 1 to %d, or 0 for the default of %d",
			rate, MaxTickRate, DefaultTickRate)
	}

	return time.Second / time.Duration(rate), nil
}

// TickNum counts fixed ticks since genesis. Tick numbers never restart, across resets of the run
// too.
type TickNum uint64

// World runs one game: its stores, its tick loop and its lifecycle. Create one with [New] and
// drive it from one goroutine at a time.
type World struct {
	game    Game
	dt      time.Duration
	genesis time.Time
	log     *slog.Logger

	tick TickNum
	// initPending is set for a fresh world and by a tick that reset the run: the next tick runs
	// Init first. It is state, so that a world restored between the two ticks still runs it.
	initPending bool
	streamEpoch uint64

	// started is set once the world has ticked, run Do or loaded state.
	started bool
	closed  bool
	// halted is the error that left the world inconsistent, or nil.
	halted error
	// busy is set inside Tick, Do and Load; writable while game code may write stores.
	busy     bool
	writable bool
	// loading is set while Load reads its source, when a view of this world must not be read.
	loading bool
	// phase is the innermost phase running, for panic attribution.
	phase string

	resetRequested bool
	snapshotNeeded bool
	droppedWrites  uint64

	ents   *entityStore
	schema []*SchemaEntry
	byType map[reflect.Type]*SchemaEntry
	byName map[string]*SchemaEntry
	// customNames holds the names of the snapshotters, which share the wire-name namespace.
	customNames map[string]bool

	tables      []anyTable
	vars        []anyVar
	timers      []*timerStore
	outboxes    []*outboxStore
	customs     []*customStore
	cmds        []clearer
	inputQueues []clearer
	// inputs maps the type of an InputItem.Body, a registered type or a pointer to one, to where
	// it is delivered.
	inputs map[reflect.Type]inputTarget

	onRestore []func(ctx *RestoreContext)
	onReset   []func()
	onDestroy []func(e Entity)

	ctx Context

	// What the running tick collects.
	replies  []Reply
	cmdSlots []cmdSlot
	events   []EmittedEvent
	live     []LiveMessage
	durable  []OutboxMessage
	arena    []byte
	// acked are the IDs AckOutbox removed since the last reported commit.
	acked []OutboxID
	// lastPost is the ID of the last durable post, when posted is set.
	lastPost OutboxID
	posted   bool
	limit    *limiter

	changes ChangeSet

	observer       Observer
	observerPanics uint64
	observerPanic  any
}

// clearer is a per-tick queue.
type clearer interface {
	clearItems()
}

// New builds a world: it calls factory with a [Registry] to register the game's stores, messages
// and hooks, and validates them. It takes at most one [Options].
//
// The world starts at tick 0 with nothing in it. Init runs at the top of the first tick, unless a
// [World.Load] replaces the state first.
func New(factory Factory, opts ...Options) (*World, error) {
	if len(opts) > 1 {
		return nil, errorf(ErrInvalidOptions, "New takes at most one Options, got %d", len(opts))
	}

	var o Options
	if len(opts) == 1 {
		o = opts[0]
	}

	dt, err := TickInterval(o.TickRate)
	if err != nil {
		return nil, err
	}

	limit, err := newLimiter(o.Outbox)
	if err != nil {
		return nil, err
	}

	if factory == nil {
		return nil, ErrNoGame
	}

	w := newWorld(o, dt, limit)
	reg := &Registry{w: w}
	game := factory(reg)
	reg.closed = true

	if err := reg.err(); err != nil {
		return nil, err
	}

	if game == nil || (reflect.ValueOf(game).Kind() == reflect.Pointer && reflect.ValueOf(game).IsNil()) {
		return nil, ErrNoGame
	}

	w.game = game
	w.bindCodecs(o.Codecs)

	return w, nil
}

func newWorld(o Options, dt time.Duration, limit *limiter) *World {
	handler := o.Log
	if handler == nil {
		handler = slog.DiscardHandler
	}

	genesis := time.Unix(0, 0).UTC()
	if !o.Genesis.IsZero() {
		genesis = o.Genesis.UTC()
	}

	w := &World{
		dt:          dt,
		genesis:     genesis,
		log:         slog.New(handler),
		initPending: true,
		ents:        newEntityStore(),
		byType:      make(map[reflect.Type]*SchemaEntry),
		byName:      make(map[string]*SchemaEntry),
		customNames: make(map[string]bool),
		inputs:      make(map[reflect.Type]inputTarget),
		limit:       limit,
		observer:    o.Observer,
	}
	w.ctx = Context{Entities: Entities{w: w}, Log: w.log, w: w}

	return w
}

// Game returns the game the factory built.
func (w *World) Game() Game {
	return w.game
}

// TickNum returns the number of the most recently committed tick. A new world is at tick 0.
func (w *World) TickNum() TickNum {
	return w.tick
}

// Interval returns the fixed duration of one tick.
func (w *World) Interval() time.Duration {
	return w.dt
}

// InitPending reports whether the next tick runs Init first: the world is fresh, or the last
// committed tick reset the run.
func (w *World) InitPending() bool {
	return w.initPending
}

// Halted returns the error that halted the world, or nil. A halted world refuses Tick and Do
// until a Load replaces its state.
func (w *World) Halted() error {
	return w.halted
}

// DroppedWrites returns how many table writes and SpawnChild calls were ignored because their
// entity was not alive. It is a diagnostic counter, not state.
func (w *World) DroppedWrites() uint64 {
	return w.droppedWrites
}

// RequestReset makes the next tick commit a reset of the run, as if game code had called
// [Context.Reset]. It is for a host's management API.
func (w *World) RequestReset() {
	w.resetRequested = true
}

// Close calls the game's [Closer.Close], if it has one, and refuses every later Tick, Do and Load.
// Closing again does nothing.
func (w *World) Close() error {
	if w.busy {
		return ErrBusy
	}

	if w.closed {
		return nil
	}

	w.closed = true

	if c, ok := w.game.(Closer); ok {
		if err := c.Close(); err != nil {
			return fmt.Errorf("world: closing the game: %w", err)
		}
	}

	return nil
}

func (w *World) simTime(tick TickNum) time.Time {
	//nolint:gosec // G115: a world does not run for the 292 years it takes to overflow int64 nanoseconds.
	return w.genesis.Add(time.Duration(tick) * w.dt)
}

// enter starts a Tick, Do or Load. A halted world admits only a Load.
func (w *World) enter(load bool) error {
	switch {
	case w.busy:
		return ErrBusy
	case w.closed:
		return ErrClosed
	case w.halted != nil && !load:
		return fmt.Errorf("%w: %w", ErrHalted, w.halted)
	}

	w.busy = true
	w.started = true

	return nil
}

func (w *World) leave() {
	w.busy = false
	w.writable = false
	w.phase = ""
}

// checkWritable panics unless game code may write stores now.
func (w *World) checkWritable(what string) {
	if !w.writable {
		panic("world: " + what + " called outside a tick, a Do or a restore hook")
	}
}
