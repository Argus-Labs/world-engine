package session

import (
	"errors"
	"io"
	"iter"
	"math"
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
)

// Connected is a host input emitted when a player's WebSocket session finishes handshake and baseline.
type Connected struct {
	Player world.Identity
}

// Disconnected is a host input emitted when a player's WebSocket session closes (and was not replaced).
type Disconnected struct {
	Player world.Identity
}

// Signals holds the registered host inputs for session lifecycle notifications.
type Signals struct {
	Connected    world.Input[Connected]
	Disconnected world.Input[Disconnected]
}

// NewSignals registers the session lifecycle host inputs on reg.
func NewSignals(reg *world.Registry) Signals {
	return Signals{
		Connected:    world.NewInput[Connected](reg, "session.Connected"),
		Disconnected: world.NewInput[Disconnected](reg, "session.Disconnected"),
	}
}

// InputCursor tracks fixed-step controls for one player. Store it via [NewInputCursors] so
// arriving tick frames acknowledge exactly the steps consumed.
type InputCursor struct {
	Through   uint32
	Available uint32
	Refilled  world.TickNum
}

// NewInputCursors registers a [world.SyncPlayer] holding each player's [InputCursor].
func NewInputCursors(reg *world.Registry) world.SyncPlayer[InputCursor] {
	return world.NewSyncPlayer[InputCursor](reg, "session.InputCursor")
}

// ErrInvalidInputBatch reports malformed fixed-step input batch bounds passed to [ApplyInputs].
var ErrInvalidInputBatch = errors.New("invalid input batch")

// ApplyInputs consumes a contiguous fixed-step input batch in sequence order.
func ApplyInputs[T any](
	tick world.TickNum, cursor *InputCursor, window uint32,
	first uint32, inputs []T, step func(T),
) error {
	if window == 0 || window > 128 {
		panic("session: input window must be 1-128 steps")
	}

	if first == 0 || len(inputs) == 0 || len(inputs) > 128 ||
		int64(first)+int64(len(inputs)-1) > math.MaxUint32 {
		return ErrInvalidInputBatch
	}

	if cursor.Through == 0 {
		cursor.Available = window
		cursor.Refilled = tick
	} else if tick > cursor.Refilled {
		replenished := min(world.TickNum(window), tick-cursor.Refilled)
		cursor.Available = min(window, cursor.Available+uint32(replenished))
		cursor.Refilled = tick
	}

	seq := first - 1
	for _, input := range inputs {
		seq++
		if seq <= cursor.Through {
			continue
		}

		if cursor.Available == 0 {
			break
		}

		step(input)

		cursor.Available--
		cursor.Through = seq
	}

	return nil
}

// RosterOption configures [NewRoster].
type RosterOption func(*rosterCfg)

type rosterCfg struct {
	grace          time.Duration
	graceOnRestore bool
}

// WithGrace keeps a disconnected player's ID active for duration d before removing it.
func WithGrace(d time.Duration) RosterOption {
	return func(c *rosterCfg) { c.grace = d }
}

// WithGraceOnRestore keeps restored members in grace on restart instead of clearing immediately.
func WithGraceOnRestore() RosterOption {
	return func(c *rosterCfg) { c.graceOnRestore = true }
}

// Roster manages one monotonic [world.ID] per connected player [world.Identity], handling
// disconnect grace windows and optional leave callbacks.
type Roster struct {
	signals        Signals
	grace          time.Duration
	graceOnRestore bool

	members   *world.Map[world.Identity, world.ID]
	byID      map[world.ID]world.Identity
	awayUntil map[world.Identity]world.TickNum
	onLeave   []func(ctx *world.Context, id world.ID, player world.Identity)
	lastTick  world.TickNum
	processed bool
}

// NewRoster registers session signals and reset/restore hooks for a player [Roster].
func NewRoster(reg *world.Registry, opts ...RosterOption) *Roster {
	var cfg rosterCfg

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	r := &Roster{
		signals:        NewSignals(reg),
		grace:          cfg.grace,
		graceOnRestore: cfg.graceOnRestore,
		members:        world.NewMap[world.Identity, world.ID](reg),
		byID:           make(map[world.ID]world.Identity),
		awayUntil:      make(map[world.Identity]world.TickNum),
	}

	reg.OnReset(func(*world.Context) {
		r.members.Clear()
		clear(r.byID)
		clear(r.awayUntil)
	})

	reg.OnRestore(func(ctx *world.Context) {
		if r.graceOnRestore && r.grace > 0 {
			until := ctx.Plus(r.grace)
			for player := range r.members.All() {
				r.awayUntil[player] = until
			}

			return
		}

		for player, id := range r.members.All() {
			r.evict(ctx, player, id)
		}
	})

	return r
}

// Signals returns the underlying [Signals].
func (r *Roster) Signals() Signals { return r.signals }

// OnLeave registers a callback invoked whenever a player's grace expires (or immediately on
// disconnect when grace is zero).
func (r *Roster) OnLeave(fn func(ctx *world.Context, id world.ID, player world.Identity)) {
	if fn != nil {
		r.onLeave = append(r.onLeave, fn)
	}
}

// Process applies this tick's Connected/Disconnected signals and expires timed-out grace windows.
// Safe to call multiple times in the same tick.
func (r *Roster) Process(ctx *world.Context) {
	if r.processed && r.lastTick == ctx.Tick {
		return
	}

	r.lastTick = ctx.Tick
	r.processed = true

	// Expire grace windows that have reached their deadline.
	for player, id := range r.members.All() {
		if until, away := r.awayUntil[player]; away && ctx.Tick >= until {
			r.evict(ctx, player, id)
		}
	}

	for ev := range r.signals.Disconnected.All(ctx) {
		id, ok := r.members.Get(ev.Player)
		if !ok {
			continue
		}

		if r.grace <= 0 {
			r.evict(ctx, ev.Player, id)
			continue
		}

		r.awayUntil[ev.Player] = ctx.Plus(r.grace)
	}

	for ev := range r.signals.Connected.All(ctx) {
		delete(r.awayUntil, ev.Player)

		if !r.members.Has(ev.Player) {
			id := ctx.NextID()
			r.members.Set(ev.Player, id)
			r.byID[id] = ev.Player
		}
	}
}

// ID returns the [world.ID] currently assigned to player (online or in grace), if present.
func (r *Roster) ID(player world.Identity) (world.ID, bool) {
	return r.members.Get(player)
}

// Online returns the [world.ID] assigned to player only when the player is currently connected
// (not disconnected in grace).
func (r *Roster) Online(player world.Identity) (world.ID, bool) {
	if _, away := r.awayUntil[player]; away {
		return 0, false
	}

	return r.members.Get(player)
}

// Encode serializes active roster members for games implementing [world.Snapshotter].
func (r *Roster) Encode(w io.Writer) error {
	var b []byte

	b = msgpack.AppendArrayHeader(b, r.members.Len())
	for player, id := range r.members.All() {
		b = msgpack.AppendArrayHeader(b, 2)
		b = msgpack.AppendString(b, string(player))
		b = msgpack.AppendUint(b, uint64(id))
	}

	_, err := w.Write(b)

	return err
}

// Decode restores roster members previously written by [Roster.Encode]. Call inside
// [world.Snapshotter.Restore]; the registered OnRestore hook then places restored members into
// grace (when [WithGraceOnRestore] is set) or evicts them.
func (r *Roster) Decode(rd io.Reader) error {
	raw, err := io.ReadAll(rd)
	if err != nil {
		return err
	}

	r.members.Clear()
	clear(r.byID)
	clear(r.awayUntil)

	dec := msgpack.NewReader(raw)

	n, err := dec.ReadArrayLen()
	if err != nil {
		return err
	}

	for range n {
		pair, err := dec.ReadArrayLen()
		if err != nil {
			return err
		}

		if pair != 2 {
			return msgpack.ErrBadType
		}

		pStr, err := dec.ReadString()
		if err != nil {
			return err
		}

		rawID, err := dec.ReadUint()
		if err != nil {
			return err
		}

		player := world.Identity(pStr)
		id := world.ID(rawID)
		r.members.Set(player, id)
		r.byID[id] = player
	}

	return nil
}

// Player returns the [world.Identity] owning id, if present.
func (r *Roster) Player(id world.ID) (world.Identity, bool) {
	p, ok := r.byID[id]
	return p, ok
}

// All iterates over all active (online or in-grace) player -> ID entries in insertion order.
func (r *Roster) All() iter.Seq2[world.Identity, world.ID] {
	return r.members.All()
}

func (r *Roster) evict(ctx *world.Context, player world.Identity, id world.ID) {
	r.members.Delete(player)
	delete(r.byID, id)
	delete(r.awayUntil, player)

	for _, fn := range r.onLeave {
		fn(ctx, id, player)
	}
}

// PlayerCommand wraps a [world.Command] with automatic [Roster] lookup, rejecting commands from
// senders that are not currently in the roster.
type PlayerCommand[T any] struct {
	roster *Roster
	cmd    world.Command[T]
}

// NewPlayerCommand registers a [world.Command] bound to roster under wireName.
func NewPlayerCommand[T any](reg *world.Registry, roster *Roster, wireName string) PlayerCommand[T] {
	return PlayerCommand[T]{
		roster: roster,
		cmd:    world.NewCommand[T](reg, wireName),
	}
}

// All yields (playerID, cmd) for every command sent by a player present in the roster,
// rejecting senders without an active roster ID.
func (pc PlayerCommand[T]) All(ctx *world.Context) iter.Seq2[world.ID, world.Cmd[T]] {
	return func(yield func(world.ID, world.Cmd[T]) bool) {
		for cmd := range pc.cmd.All(ctx) {
			id, ok := pc.roster.Online(cmd.Sender)
			if !ok {
				cmd.Reject("not connected")
				continue
			}

			if !yield(id, cmd) {
				return
			}
		}
	}
}
