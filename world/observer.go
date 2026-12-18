package world

// TickOutcome is how a tick ended, as an Observer is told.
type TickOutcome uint8

// Tick outcomes.
const (
	// TickCommitted: the tick ran and its changes are the world's state.
	TickCommitted TickOutcome = iota + 1
	// TickPanicked: game code panicked; nothing was committed and the world is halted.
	TickPanicked
)

// String returns the lower-case outcome label.
func (o TickOutcome) String() string {
	switch o {
	case TickCommitted:
		return "committed"
	case TickPanicked:
		return "panicked"
	default:
		return unknownLabel
	}
}

// Observer is told where a tick is as it runs, so that a host can time each phase and open tracing
// spans around them. The world reads no clock and imports no telemetry: the host's implementation
// does both.
//
// For one call of [World.Tick] the world calls, in order:
//
//	TickBegin
//	  PhaseBegin, PhaseEnd      once per Context.Phase, nested as the phases are
//	  CommitBegin, CommitEnd    only when nothing panicked
//	TickEnd
//
// When game code panics, no further phase or commit is reported and TickEnd follows with
// TickPanicked.
//
// An observer is given no state and must not call the world. If one of its methods panics, the
// world recovers the panic and drops it: [World.ObserverPanics] counts them. The world does not
// call the observer from Do or Load.
type Observer interface {
	// TickBegin is called when a tick starts, before its inputs are delivered.
	TickBegin(tick TickNum)
	// PhaseBegin is called when a [Context.Phase] starts.
	PhaseBegin(name string)
	// PhaseEnd is called when a [Context.Phase] returns.
	PhaseEnd(name string)
	// CommitBegin is called when game code has returned, before the tick's changes are settled.
	CommitBegin()
	// CommitEnd is called when the ChangeSet is built.
	CommitEnd()
	// TickEnd is called last. A tick that panicked reports the number it would have had.
	TickEnd(tick TickNum, outcome TickOutcome)
}

// ObserverPanics returns how many panics the world has recovered from its Observer and dropped,
// and the value of the most recent one.
func (w *World) ObserverPanics() (uint64, any) {
	return w.observerPanics, w.observerPanic
}

// observe makes one call on the observer, which the caller has checked is set, and drops a panic.
func (w *World) observe(call func(o Observer)) {
	defer func() {
		if r := recover(); r != nil {
			w.observerPanics++
			w.observerPanic = r
		}
	}()

	call(w.observer)
}
