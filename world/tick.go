package world

import (
	"fmt"
	"slices"
	"time"
)

// DefaultTickRate is the fixed tick rate used when Options.TickRate is omitted.
const DefaultTickRate = 20

// MaxTickRate is the greatest tick rate a world can have: a tick every nanosecond, the shortest
// interval a [time.Duration] holds. At a greater rate a tick's interval would be zero.
const MaxTickRate = int(time.Second)

// TickInterval returns the fixed interval of a tick at rate ticks per second, zero meaning
// DefaultTickRate. A rate that is negative or above MaxTickRate has no interval, and is an error
// that wraps [ErrInvalidTickRate]: NewWithOptions returns it, and a host or a tool that takes a rate
// checks it with this before it starts anything.
func TickInterval(rate int) (time.Duration, error) {
	switch {
	case rate == 0:
		rate = DefaultTickRate
	case rate < 0 || rate > MaxTickRate:
		return 0, fmt.Errorf("%w: %d ticks a second: want 1 to %d, or 0 for the default of %d",
			ErrInvalidTickRate, rate, MaxTickRate, DefaultTickRate)
	}

	return time.Second / time.Duration(rate), nil
}

// TickNum counts fixed ticks since genesis.
type TickNum uint64

// Tick is passed to every system.
type Tick struct {
	Number  TickNum
	dt      time.Duration
	genesis int64 // Unix nanoseconds
}

// Duration returns the fixed duration of one tick.
func (t Tick) Duration() time.Duration {
	if t.dt <= 0 {
		return time.Second / DefaultTickRate
	}

	return t.dt
}

// Ticks converts d into whole ticks, rounded up. Non-positive durations return 0.
func (t Tick) Ticks(d time.Duration) TickNum {
	if d <= 0 {
		return 0
	}

	dt := t.Duration()
	//nolint:gosec // G115: d > 0 and dt > 0 guarantee a positive quotient.
	return TickNum(1 + (d-1)/dt)
}

// Plus returns the tick number d from now, rounded up to whole ticks.
func (t Tick) Plus(d time.Duration) TickNum {
	return t.Number + t.Ticks(d)
}

// Time returns the tick's simulated time, genesis + Number*Duration, in UTC. It depends only on
// Options and the tick number, never on the wall clock, so it is safe to use in systems.
func (t Tick) Time() time.Time {
	//nolint:gosec // G115: a world does not run for the 292 years it takes to overflow int64 nanoseconds.
	return time.Unix(0, t.genesis+int64(t.Number)*int64(t.Duration())).UTC()
}

func (s *World) tickAt(n TickNum) Tick {
	return Tick{Number: n, dt: s.dt, genesis: s.genesis}
}

// TickNum returns the number of the most recently committed tick. A new world is at tick 0.
func (s *World) TickNum() TickNum {
	return s.tickNum
}

// TickResult is what a committed tick produced. Its slices, and the pointers inside them, are
// reused by the next call to Tick, whether or not that call commits: a Tick that aborts has already
// overwritten the Replies and emptied the event buffers of the result before it. Copy what must
// outlive the next call.
type TickResult struct {
	Tick    TickNum
	Changes ChangeSet
	// Replies holds one Reply per input, in input order.
	Replies []Reply
	// Digest is the world's state digest after this tick.
	Digest uint64
}

// Tick advances one step, running every system in schedule order. Call Tick()
// for a step without inputs or pass the inputs in delivery order.
//
// If a system panics, Tick returns an *AbortError, which unwraps to ErrTickAborted, and the world
// is exactly as it was before the call: same state, same tick number, same digest. Calling Tick
// again is safe.
//
// What an aborted Tick does not keep is the previous TickResult. Every call, aborted or not, reuses
// the buffers behind the last result's Replies and events: finish with the result of tick N before
// calling Tick for N+1, on the retry path too.
func (s *World) Tick(inputs ...Input) (TickResult, error) {
	return s.tick(inputs, s.systems, 0, false)
}

// TickSystem runs one tick in which only the named system runs. It is for tests that exercise a
// system against prepared state; a command for any other system is replied to with ErrUnhandled.
//
// Because the systems that would send it do not run, the input of a TickSystem tick may also hold,
// from HostIdentity, a value of any declared signal, External or not: the named system receives it
// as if an earlier system had sent it. Tick refuses such an input.
func (s *World) TickSystem(name string, in ...Input) (TickResult, error) {
	i := slices.IndexFunc(s.systems, func(sys *registeredSystem) bool { return sys.name == name })
	if i < 0 {
		return TickResult{}, fmt.Errorf("%w: %s", ErrUnknownSystem, name)
	}

	return s.tick(in, s.systems[i:i+1], i, true)
}

// tick runs one tick over systems, which start at index first of the schedule. With lone set the
// tick is a TickSystem tick, whose inputs may hold signals that are not External.
func (s *World) tick(in []Input, systems []*registeredSystem, first int, lone bool) (TickResult, error) {
	if err := s.initialize(); err != nil {
		return TickResult{}, err
	}

	s.enter()
	defer s.leave()

	tick := s.tickAt(s.tickNum + 1)
	observed := s.observer != nil

	if observed {
		s.observeTickBegin(tick.Number)
	}

	s.admit(in, lone)

	s.log.tick = tick.Number
	s.tx.tick = tick.Number
	s.tx.dead0 = s.tx.deadWrites

	// The tick after a reset starts by building the run's starting state again.
	inits := 0
	if s.initPending {
		inits = len(s.inits)
		systems = slices.Concat(s.inits, systems)
	}

	for i, sys := range systems {
		// An Init system is reported by its index among the Init systems.
		index, init := i, i < inits
		if !init {
			index = first + i - inits
		}

		if observed {
			s.observeSystemBegin(index, init)
		}

		err := s.runSystem(sys, tick)

		if observed {
			s.observeSystemEnd(index, init)
		}

		if err != nil {
			s.abort()
			// What a derived resource saw of the tick is gone from the tables.
			s.invalidateResources()

			if observed {
				s.observeTickEnd(tick.Number, TickAborted)
			}

			return TickResult{}, err
		}
	}

	s.tickNum = tick.Number
	// The Init systems have run if they were pending. An edit made between the reset and this tick
	// commits without a tick, and so leaves them pending.
	s.initPending = false

	if observed {
		s.observeCommitBegin()
	}

	s.commit()

	if observed {
		s.observeCommitEnd()
		s.observeTickEnd(tick.Number, TickCommitted)
	}

	return TickResult{Tick: s.tickNum, Changes: s.changes, Replies: s.replies, Digest: s.digest}, nil
}

// commit ends a tick: it settles what changed, removes deleted rows, frees destroyed entities,
// drops drained queue items, removes acknowledged outbox entries and keeps posted ones, and builds
// the ChangeSet and the digest. If a system requested a reset it then wipes the run instead: see
// commitState.
func (s *World) commit() {
	cs := &s.changes
	cs.Tick = s.tickNum
	cs.Reset = s.tx.reset
	cs.Tables = cs.Tables[:0]
	cs.Singletons = cs.Singletons[:0]
	cs.Queues = cs.Queues[:0]
	cs.Events = cs.Events[:0]
	cs.Outbox = cs.Outbox[:0]
	cs.OutboxAcked = cs.OutboxAcked[:0]

	s.commitState(cs)
	cs.Spawned = s.ents.spawnedOut
	cs.Destroyed = s.ents.destroyedOut

	for _, q := range s.cmds {
		q.finish(s.replies)
	}

	for _, ev := range s.events {
		if batch, ok := ev.batch(); ok {
			cs.Events = append(cs.Events, batch)
		}
	}

	s.digest = s.computeDigest()
}

// commitState commits the entity store, the tables, the singletons, the queues and the outboxes,
// and lists what changed in cs when it is not nil.
//
// A tick that requested a reset commits to the state a new world has before its Init systems run:
// no entities and no entity slots, empty tables, and every singleton and queue that is not
// PerWorld zero. The ones that are PerWorld commit as in any tick, and so does every outbox: a
// reset never drops a message. Derived resources are invalidated, and the next tick runs the Init
// systems first.
func (s *World) commitState(cs *ChangeSet) {
	report := cs != nil
	reset := s.tx.reset

	if reset {
		s.ents.commitReset(report)
	} else {
		s.ents.commit(report)
	}

	for _, tbl := range s.tables {
		if reset {
			tbl.commitReset(report)
		} else {
			tbl.commit(report)
		}

		if change, ok := tbl.base().change(); report && ok {
			cs.Tables = append(cs.Tables, change)
		}
	}

	s.commitCells(cs, reset)
	// A reset keeps every outbox: see Outbox. This is the one place that decides it.
	s.commitOutboxes(cs)

	if reset {
		s.invalidateResources()
		s.initPending = true
	}

	s.tx.reset = false
}

// commitCells commits the singletons and the queues. A reset empties the ones that belong to the
// run.
func (s *World) commitCells(cs *ChangeSet, reset bool) {
	report := cs != nil

	for _, cell := range s.singletons {
		base := cell.base()

		var changed bool
		if reset && !base.entry.PerWorld {
			changed = cell.commitReset()
		} else {
			changed = cell.commit()
		}

		if report && changed {
			cs.Singletons = append(
				cs.Singletons,
				SingletonChange{Name: base.entry.Name, Entry: base.entry, Ptr: base.ptr},
			)
		}
	}

	for _, q := range s.queues {
		base := q.base()

		if reset && !base.entry.PerWorld {
			q.commitReset(report)
		} else {
			q.commit(report)
		}

		if change, ok := base.change(); report && ok {
			cs.Queues = append(cs.Queues, change)
		}
	}
}

// commitSetup commits writes made outside a tick. It reports nothing, and leaves alone the lists
// the last TickResult still points at.
func (s *World) commitSetup() {
	s.commitState(nil)
	s.digest = s.computeDigest()
}

// abort undoes the running tick: every written row goes back to its tick-start shadow, rows and
// entity slots added since are dropped, deletes and destroys are unmarked, queues get back what
// was drained and lose what was pushed, outboxes lose what was posted and keep what was to be
// acknowledged, and the signal, event and command buffers are emptied. A requested reset is
// forgotten; a pending run of the Init systems stays pending. The digest is untouched, because
// only a commit changes it.
func (s *World) abort() {
	for _, tbl := range s.tables {
		tbl.abort()
	}

	for _, cell := range s.singletons {
		cell.abort()
	}

	s.ents.abort()

	for _, sig := range s.signals {
		sig.reset()
	}

	for _, ev := range s.events {
		ev.truncate(0)
	}

	for _, q := range s.cmds {
		q.reset()
	}

	for _, q := range s.queues {
		q.abort()
	}

	s.abortOutboxes()

	tx := s.tx
	tx.inSavepoint, tx.inEach, tx.track, tx.reset = false, false, false, false
	tx.updating = 0
	tx.deadWrites = tx.dead0
	tx.log = tx.log[:0]
	tx.sysMut = tx.sysMut[:0]
	tx.imaged = tx.imaged[:0]
}
