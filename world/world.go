package world

import (
	"fmt"
	"reflect"
	"time"
)

// World holds the state and systems of one deterministic simulation.
// Use [New] to create a world and drive it from one goroutine at a time.
type World struct {
	// A definition can be inspected before choosing a server or a local
	// simulation. Local state starts only after that choice.
	definition *Definition
	initErr    error

	dt      time.Duration
	genesis int64
	tickNum TickNum
	digest  uint64
	// initPending is set by a tick that reset the run: the next tick starts with the Init systems.
	// It is state, so that a world restored between the two ticks still runs them.
	initPending bool

	tx   *txState
	ents *entityStore

	schema []*SchemaEntry
	byType map[reflect.Type]*SchemaEntry
	byName map[string]*SchemaEntry

	tables           []anyTable
	tablesByType     map[reflect.Type]anyTable
	singletons       []anySingleton
	singletonsByType map[reflect.Type]anySingleton
	signals          []anySignal
	signalsByType    map[reflect.Type]anySignal
	cmds             []anyCmdQueue
	cmdsByType       map[reflect.Type]anyCmdQueue
	events           []anyEventStream
	eventsByType     map[reflect.Type]anyEventStream
	queues           []anyQueue
	queuesByType     map[reflect.Type]anyQueue
	outboxes         []anyOutbox
	outboxesByType   map[reflect.Type]anyOutbox
	// limit enforces Options.Outbox. It is nil when the options set no limit.
	limit *limiter
	// acks are the IDs this tick's OutboxAck inputs named. The commit removes those entries.
	acks            []OutboxID
	resources       []*resource
	resourcesByType map[reflect.Type]*resource
	// inputs maps the type of an Input.Body, a registered type or a pointer to one, to where it is
	// delivered.
	inputs map[reflect.Type]inputTarget
	log    *logSink

	systems []*registeredSystem
	inits   []*registeredSystem

	replies []Reply
	changes ChangeSet
	busy    bool
	// loading is set while Load reads its source, when a view of this world must not be read.
	loading bool
	// rejection is where replyError looks for a RejectionError in an error chain.
	rejection *RejectionError

	observer Observer
	// observerPanics counts the panics recovered from the observer; observerPanic is the last one.
	observerPanics uint64
	observerPanic  any
}

// New validates the manifest and prepares its schema and schedule. A standalone
// module starts in memory. For a game, either inspect the schedule and call Run
// or access state to start the local simulation.
func New(manifest Manifest) (*World, error) {
	def, err := resolve(manifest)
	if err != nil {
		return nil, err
	}

	if def.main == nil {
		return NewWithOptions(def.options, def.modules...)
	}

	s, err := prepare(def.options, def.modules)
	if err != nil {
		return nil, err
	}

	s.definition = &def

	return s, nil
}

// NewWithOptions creates a local simulation and runs its Init systems immediately.
func NewWithOptions(opts Options, mods ...ModuleDef) (*World, error) {
	s, err := prepare(opts, mods)
	if err != nil {
		return nil, err
	}

	if err := s.runInit(); err != nil {
		return nil, err
	}

	return s, nil
}

// Run serves a generated game until SIGINT or SIGTERM and returns startup or
// shutdown errors to the caller. Use [Main] for command-line modes and exit
// codes. Schema and schedule inspection are safe before Run. Starting a local
// simulation precludes Run.
func (s *World) Run() error {
	if s.definition == nil {
		return ErrWorldStarted
	}

	if run := s.definition.run; run != nil {
		return run(s.definition.Modules()...)
	}

	Main(*s.definition)

	return nil
}

func (s *World) initialize() error {
	if s.definition != nil {
		s.definition = nil
		s.initErr = s.runInit()
	}

	return s.initErr
}

func (s *World) ready() {
	if err := s.initialize(); err != nil {
		panic(err)
	}
}

func prepare(opts Options, mods []ModuleDef) (*World, error) {
	dt, err := TickInterval(opts.TickRate)
	if err != nil {
		return nil, err
	}

	tx := &txState{}
	s := &World{
		dt:               dt,
		tx:               tx,
		ents:             newEntityStore(tx),
		byType:           make(map[reflect.Type]*SchemaEntry),
		byName:           make(map[string]*SchemaEntry),
		tablesByType:     make(map[reflect.Type]anyTable),
		singletonsByType: make(map[reflect.Type]anySingleton),
		signalsByType:    make(map[reflect.Type]anySignal),
		cmdsByType:       make(map[reflect.Type]anyCmdQueue),
		eventsByType:     make(map[reflect.Type]anyEventStream),
		queuesByType:     make(map[reflect.Type]anyQueue),
		outboxesByType:   make(map[reflect.Type]anyOutbox),
		resourcesByType:  make(map[reflect.Type]*resource),
		inputs:           make(map[reflect.Type]inputTarget),
		log:              &logSink{handler: opts.Log},
		observer:         opts.Observer,
	}

	if !opts.Genesis.IsZero() {
		s.genesis = opts.Genesis.UnixNano()
	}

	// Every world takes acknowledgements, with or without an outbox: see OutboxAck.
	s.inputs[reflect.TypeFor[OutboxAck]()] = ackTarget{world: s}
	s.inputs[reflect.TypeFor[*OutboxAck]()] = ackTarget{world: s}

	b := &worldBuilder{world: s, plans: newPlanBuilder()}
	if err := b.installModules(mods); err != nil {
		return nil, err
	}

	// Before the systems bind: a Post takes the limiter with it.
	if s.limit, err = newLimiter(opts.Outbox, s.Schema()); err != nil {
		return nil, err
	}

	if err := b.bindSystems(opts.Stages); err != nil {
		return nil, err
	}

	return s, nil
}

// runInit runs the Init systems as the genesis transaction. Their writes are the state at tick 0
// and are not reported in any ChangeSet. After a reset they run again inside the next tick, where
// their writes are reported like any system's.
func (s *World) runInit() error {
	tick := s.tickAt(0)

	for _, sys := range s.inits {
		if err := s.runSystem(sys, tick); err != nil {
			s.abort()
			return fmt.Errorf("%w: %w", ErrInitFailed, err)
		}
	}

	s.commitSetup()

	return nil
}

// enter refuses a call made from inside a system, where it would corrupt the running tick.
func (s *World) enter() {
	s.ready()

	if s.busy {
		panic("world: the world was called from inside a system")
	}

	s.busy = true
}

func (s *World) leave() {
	s.busy = false
}

// DroppedWrites returns how many Set and SpawnChild calls were ignored because their entity was
// not alive. It is a diagnostic counter, not state: it is in no digest, checkpoint or view. A
// command that is rejected and a tick that aborts take back what they counted.
func (s *World) DroppedWrites() uint64 {
	s.ready()
	return s.tx.deadWrites
}
