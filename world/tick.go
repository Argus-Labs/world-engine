package world

import (
	"runtime/debug"
	"slices"
	"time"
)

// TickResult is what a committed tick produced. Its slices, and the pointers inside them, are
// reused by the next Tick, Do or Load: copy what must outlive that.
type TickResult struct {
	Tick    TickNum
	Changes ChangeSet
	// Replies holds one Reply per input, in input order.
	Replies []Reply
	// SnapshotNeeded is set when the state this tick committed must be snapshotted before the host
	// releases what depends on it: the tick, or a Do since the last tick, posted a durable message,
	// admitted a durable input or called [Context.RequestSnapshot].
	SnapshotNeeded bool
}

// Tick advances one step: it delivers the inputs, runs Init if it is pending and then Update, and
// commits. The tick's wall time is its simulated time; use [World.TickAt] to give the host's.
//
// If game code panics, Tick returns a [*PanicError], nothing is committed and the world is halted:
// what the tick wrote before the panic is not undone, so only a Load can make the world consistent
// again.
func (w *World) Tick(inputs ...InputItem) (TickResult, error) {
	return w.TickAt(time.Time{}, inputs...)
}

// TickAt is Tick with the host's wall clock at the tick boundary, for [Context.WallTime]. A zero
// wall time means the tick's simulated time.
func (w *World) TickAt(wall time.Time, inputs ...InputItem) (TickResult, error) {
	if err := w.enter(false); err != nil {
		return TickResult{}, err
	}
	defer w.leave()

	tick := w.tick + 1
	observed := w.observer != nil

	if observed {
		w.observe(func(o Observer) { o.TickBegin(tick) })
	}

	w.begin(tick, wall)
	w.admit(inputs)

	err := w.protect("update", w.update)
	if err == nil {
		if observed {
			w.observe(Observer.CommitBegin)
		}

		err = w.protect("commit", func() { w.commit(true) })
	}

	if err != nil {
		w.halted = err

		if observed {
			w.observe(func(o Observer) { o.TickEnd(tick, TickPanicked) })
		}

		return TickResult{}, err
	}

	w.tick = tick

	if observed {
		w.observe(Observer.CommitEnd)
		w.observe(func(o Observer) { o.TickEnd(tick, TickCommitted) })
	}

	result := TickResult{Tick: tick, Changes: w.changes, Replies: w.replies, SnapshotNeeded: w.snapshotNeeded}
	w.snapshotNeeded = false

	return result, nil
}

// update runs the game's part of a tick.
func (w *World) update() {
	if w.initPending {
		if init, ok := w.game.(Initializer); ok {
			w.phase = "init"
			init.Init(&w.ctx)
			w.phase = "update"
		}

		w.initPending = false
	}

	w.game.Update(&w.ctx)
}

// Do runs fn with a [Context] outside the tick loop, at the last committed tick, and commits what
// it did without a tick: no tick number, no ChangeSet, no replies. Events and live messages it
// emits are dropped; durable posts are kept, and a snapshot is requested of the next tick. It is
// for tests, tools and one-off setup before clients connect. It does not run Init.
//
// A panic in fn halts the world as a panic in a tick does, and Do returns the [*PanicError].
func (w *World) Do(fn func(ctx *Context)) error {
	if err := w.enter(false); err != nil {
		return err
	}
	defer w.leave()

	w.begin(w.tick, time.Time{})
	w.admit(nil)

	err := w.protect("do", func() { fn(&w.ctx) })
	if err == nil {
		err = w.protect("commit", func() { w.commit(false) })
	}

	if err != nil {
		w.halted = err
	}

	return err
}

// begin readies the world to run game code at tick.
func (w *World) begin(tick TickNum, wall time.Time) {
	if wall.IsZero() {
		wall = w.simTime(tick)
	}

	w.ctx.Tick = tick
	w.ctx.wall = wall
	w.writable = true
	w.clearScratch()
}

// clearScratch empties what the last tick collected for its result.
func (w *World) clearScratch() {
	w.arena = w.arena[:0]
	w.events = w.events[:0]
	w.live = w.live[:0]
	w.durable = w.durable[:0]
	w.replies = w.replies[:0]
	clear(w.cmdSlots)
	w.cmdSlots = w.cmdSlots[:0]
}

// protect runs fn under phase and turns a panic into a PanicError naming the innermost phase.
func (w *World) protect(phase string, fn func()) (err error) {
	w.phase = phase

	defer func() {
		if r := recover(); r != nil {
			err = &PanicError{Phase: w.phase, Panic: r, Stack: debug.Stack()}
		}
	}()

	fn()

	return nil
}

// commit ends a tick, a Do or a restore: it replies to the commands, frees destroyed entities,
// settles and compacts the stores, and applies a requested reset. With report set it builds the
// ChangeSet; without, the changes are committed silently.
func (w *World) commit(report bool) {
	w.finishCommands()

	reset := w.resetRequested
	w.resetRequested = false

	cs := &w.changes
	if report {
		cs.Tick = w.ctx.Tick
		cs.Reset = reset
		cs.Tables = cs.Tables[:0]
		cs.Vars = cs.Vars[:0]
	}

	if reset {
		w.ents.commitReset(report)
	} else {
		w.ents.commit(report)
	}

	for _, t := range w.tables {
		if reset {
			t.commitReset(report)
		} else {
			t.commit(report)
		}

		if change, ok := t.change(); report && ok {
			cs.Tables = append(cs.Tables, change)
		}
	}

	w.commitVars(cs, reset, report)

	if reset {
		w.resetRun()
	}

	if !report {
		w.clearScratch()
		return
	}

	cs.Spawned = w.ents.spawnedOut
	cs.Destroyed = w.ents.destroyedOut
	cs.Events = w.events
	cs.LiveOutbox = w.live
	cs.DurableOutbox = w.durable
	cs.OutboxAcked = append(cs.OutboxAcked[:0], w.acked...)
	slices.SortFunc(cs.OutboxAcked, OutboxID.Compare)

	w.acked = w.acked[:0]
}

func (w *World) commitVars(cs *ChangeSet, reset, report bool) {
	for _, v := range w.vars {
		entry := v.entryOf()

		var changed bool
		if reset && !entry.PerWorld {
			changed = v.commitReset()
		} else {
			changed = v.commit()
		}

		if report && changed {
			cs.Vars = append(cs.Vars, VarChange{Name: entry.Name, Entry: entry, Ptr: v.ptr()})
		}
	}
}

// resetRun clears what belongs to the run apart from entities, tables and vars, marks Init
// pending, and runs the OnReset hooks.
func (w *World) resetRun() {
	for _, s := range w.timers {
		if !s.entry.PerWorld {
			s.clearItems()
		}
	}

	for _, c := range w.customs {
		if !c.perWorld {
			if err := c.load(0, nil); err != nil {
				panic(err)
			}
		}
	}

	w.initPending = true
	w.writable = false
	w.phase = "reset"

	for _, hook := range w.onReset {
		hook()
	}
}
