package world

import (
	"io"
	"log/slog"
	"time"
)

// Game is implemented by a shard's root simulation object. Update advances the simulation by one
// tick in explicit Go order.
type Game interface {
	Update(ctx *Context)
}

// Initializer is optionally implemented by a Game to build starting state on tick 1 of a fresh run
// and on the first tick after [Context.RequestReset].
type Initializer interface {
	Init(ctx *Context)
}

// Restorer is optionally implemented by a Game to rebuild ephemeral runtime state (such as Box2D
// worlds or Lua caches) after snapshot restore, before the next tick runs.
type Restorer interface {
	OnRestore(ctx *Context)
}

// Resetter is optionally implemented by a Game to clear plain Go private state when a reset commits.
type Resetter interface {
	OnReset(ctx *Context)
}

// Snapshotter is optionally implemented by a Game that opts into whole-state persistence. The
// engine automatically wraps its own state (tick, nextID, initPending, and all sync stores) around
// the payload written by Snapshot and read by Restore.
type Snapshotter interface {
	Snapshot(w io.Writer) error
	Restore(r io.Reader) error
}

// Closer is optionally implemented by a Game to release resources when [World.Close] runs.
type Closer interface {
	Close() error
}

// Factory registers stores and messages on reg and returns the root Game.
type Factory func(reg *Registry) Game

// MakeFactory adapts a typed constructor func(*Registry) G into a [Factory].
func MakeFactory[G Game](fn func(reg *Registry) G) Factory {
	return func(reg *Registry) Game { return fn(reg) }
}

// Options configures a [World] built by [New].
type Options struct {
	// TickRate is ticks per second. Zero defaults to DefaultTickRate (20 Hz).
	TickRate int
	// Logger receives simulation log output. Nil defaults to a discard logger.
	Logger *slog.Logger
	// Now supplies wall-clock time captured once at the start of each tick. Nil defaults to time.Now.
	Now func() time.Time
}

// DefaultTickRate is the default simulation tick rate in Hz.
const DefaultTickRate = 20

// Context carries per-tick state and helpers passed to Init, Update, OnRestore, and OnReset.
type Context struct {
	Tick TickNum
	Log  *slog.Logger

	w        *World
	wallTime time.Time
}

// Interval returns the duration of one simulation tick.
func (c *Context) Interval() time.Duration {
	return c.w.interval
}

// Ticks returns how many ticks cover duration d (rounded up to at least 1 when d > 0).
func (c *Context) Ticks(d time.Duration) TickNum {
	if d <= 0 {
		return 0
	}

	n := d / c.w.interval
	if d%c.w.interval != 0 {
		n++
	}

	return TickNum(n) //nolint:gosec // G115: d > 0 guarantees n >= 1
}

// Plus returns the tick number reached after duration d from the current tick.
func (c *Context) Plus(d time.Duration) TickNum {
	return c.Tick + c.Ticks(d)
}

// WallTime returns the wall-clock timestamp captured once at the start of the current tick.
func (c *Context) WallTime() time.Time {
	return c.wallTime
}

// NextID allocates the next monotonic [ID] (starting at 1, never reused or reset).
func (c *Context) NextID() ID {
	c.w.checkWritable("Context.NextID")
	c.w.nextID++

	return c.w.nextID
}

// RequestReset schedules a reset of the run at the end of the current tick. Sync stores clear,
// OnReset hooks run, and the next tick runs Init before Update. NextID never resets.
func (c *Context) RequestReset() {
	c.w.checkWritable("Context.RequestReset")
	c.w.resetRequested = true
}
