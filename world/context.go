package world

import (
	"log/slog"
	"time"
)

// Context is what game code receives in Init, Update, OnRestore and [World.Do]: the tick being
// run, the entities, a logger, and the calls that act on the tick as a whole. It is valid only
// during the call it was passed to.
type Context struct {
	// Tick is the number of the tick being run. Inside Do and OnRestore it is the last committed
	// tick.
	Tick TickNum
	// Entities spawns, destroys and looks up entities.
	Entities Entities
	// Log writes to the host's handler ([Options.Log]).
	Log *slog.Logger

	w    *World
	wall time.Time
}

// SimTime returns the tick's simulated time: genesis + Tick*interval, in UTC.
func (c *Context) SimTime() time.Time {
	return c.w.simTime(c.Tick)
}

// WallTime returns the host's wall clock as captured at the tick boundary, for external deadlines.
// It is [Context.SimTime] when the host gave none.
func (c *Context) WallTime() time.Time {
	return c.wall
}

// Interval returns the fixed duration of one tick.
func (c *Context) Interval() time.Duration {
	return c.w.dt
}

// Ticks converts d into whole ticks, rounded up. Non-positive durations return 0.
func (c *Context) Ticks(d time.Duration) TickNum {
	if d <= 0 {
		return 0
	}

	//nolint:gosec // G115: d > 0 and dt > 0 make the quotient positive.
	return TickNum(1 + (d-1)/c.w.dt)
}

// Plus returns the tick number d from this tick, rounded up to whole ticks.
func (c *Context) Plus(d time.Duration) TickNum {
	return c.Tick + c.Ticks(d)
}

// Phase runs fn as a named phase of the tick: the [Observer] is told when it begins and ends, and
// a panic inside it is attributed to it in the [PanicError]. Phases nest.
func (c *Context) Phase(name string, fn func()) {
	w := c.w
	prev := w.phase
	w.phase = name

	if w.observer != nil {
		w.observe(func(o Observer) { o.PhaseBegin(name) })
	}

	fn()

	if w.observer != nil {
		w.observe(func(o Observer) { o.PhaseEnd(name) })
	}

	w.phase = prev
}

// Reset ends the run when the tick commits. Every entity is destroyed, with generations that keep
// counting up; every table is emptied; every var, timer store and snapshotter that is not
// [PerWorld] is cleared; outboxes are kept. Then the hooks registered with [Registry.OnReset] run,
// and the next tick starts with Init.
func (c *Context) Reset() {
	c.w.resetRequested = true
}

// RequestSnapshot asks the host to snapshot the state this tick commits ([TickResult.SnapshotNeeded]),
// for a durable change that must not wait for the next periodic snapshot.
func (c *Context) RequestSnapshot() {
	c.w.snapshotNeeded = true
}

// RestoreContext is what a hook registered with [Registry.OnRestore] receives. It can spawn,
// destroy and write stores; it cannot emit, send or read commands.
type RestoreContext struct {
	// Tick is the restored tick.
	Tick TickNum
	// Entities spawns, destroys and looks up entities.
	Entities Entities
	// Log writes to the host's handler ([Options.Log]).
	Log *slog.Logger

	w *World
}

// SimTime returns the restored tick's simulated time.
func (c *RestoreContext) SimTime() time.Time {
	return c.w.simTime(c.Tick)
}
