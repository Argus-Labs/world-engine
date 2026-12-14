package world

// TickOutcome is how a tick ended, as an Observer is told.
type TickOutcome uint8

// Tick outcomes.
const (
	// TickCommitted: every system ran and the tick's changes are the world's state.
	TickCommitted TickOutcome = iota + 1
	// TickAborted: a system panicked and the world is as it was before the tick.
	TickAborted
)

// String returns the lower-case outcome label.
func (o TickOutcome) String() string {
	switch o {
	case TickCommitted:
		return "committed"
	case TickAborted:
		return "aborted"
	default:
		return "unknown"
	}
}

// Observer is told where a tick is as it runs, so that a host can time each system and each phase
// and open tracing spans around them. The core reads no clock and imports no telemetry: the host's
// implementation does both.
//
// For one call of [World.Tick] or [World.TickSystem] the world calls, in order:
//
//	TickBegin
//	  SystemBegin, SystemEnd    once per system that runs, in run order
//	  CommitBegin, CommitEnd    only when no system panicked
//	TickEnd
//
// What lies between TickBegin and the first SystemBegin is the delivery of the inputs. When a
// system panics its SystemEnd is still called, no later system is reported, the commit calls are
// skipped, and TickEnd follows with TickAborted once the world has been put back as it was.
//
// An observer is given no state and cannot affect a tick. It must not call the world. If one of
// its methods panics, the world recovers the panic and drops it: the tick runs on exactly as it
// would have with no observer, because code that is not part of the simulation must not decide
// what a tick computes. [World.ObserverPanics] counts the panics dropped.
//
// The world does not call the observer during startup, when the Init systems build the genesis
// state, from an edit made outside a tick, or from Checkpoint, Restore and Load. It does call it
// for every tick a journal replays: a replayed tick is a tick like any other to the world, and the
// host that set [World.SetReplaying] knows what to do with its timings.
type Observer interface {
	// TickBegin is called when a tick starts, before its inputs are delivered. tick is the number
	// the tick will have if it commits.
	TickBegin(tick TickNum)
	// SystemBegin is called before a system runs. index is the system's index in
	// [World.Schedule]. With init set, the system is one of the Init systems that start the tick
	// after a reset of the run, and index is its index in [World.InitSchedule].
	SystemBegin(index int, init bool)
	// SystemEnd is called when the system has returned or panicked.
	SystemEnd(index int, init bool)
	// CommitBegin is called when every system has run, before the tick's changes are settled.
	CommitBegin()
	// CommitEnd is called when the ChangeSet and the digest are built.
	CommitEnd()
	// TickEnd is called last. An aborted tick reports the number it would have had.
	TickEnd(tick TickNum, outcome TickOutcome)
}

// ObserverPanics returns how many panics the world has recovered from its Observer and dropped,
// and the value of the most recent one. It is a diagnostic, not state.
func (s *World) ObserverPanics() (uint64, any) {
	s.ready()
	return s.observerPanics, s.observerPanic
}

// The functions below each make one call on the observer. The caller has checked that there is
// one, so a world without an observer pays one comparison per call site and nothing else.

func (s *World) observeTickBegin(tick TickNum) {
	defer s.dropObserverPanic()

	s.observer.TickBegin(tick)
}

func (s *World) observeSystemBegin(index int, init bool) {
	defer s.dropObserverPanic()

	s.observer.SystemBegin(index, init)
}

func (s *World) observeSystemEnd(index int, init bool) {
	defer s.dropObserverPanic()

	s.observer.SystemEnd(index, init)
}

func (s *World) observeCommitBegin() {
	defer s.dropObserverPanic()

	s.observer.CommitBegin()
}

func (s *World) observeCommitEnd() {
	defer s.dropObserverPanic()

	s.observer.CommitEnd()
}

func (s *World) observeTickEnd(tick TickNum, outcome TickOutcome) {
	defer s.dropObserverPanic()

	s.observer.TickEnd(tick, outcome)
}

// dropObserverPanic recovers a panic raised by the observer. It runs nothing of the host's: a
// second panic here would leave Tick half way through a tick.
func (s *World) dropObserverPanic() {
	if r := recover(); r != nil {
		s.observerPanics++
		s.observerPanic = r
	}
}
