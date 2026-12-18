package world

import (
	"cmp"
	"iter"
	"slices"
)

// Timers is a durable store of messages that come due at a later tick. Create one with
// [NewTimers] inside a [Factory]. Its contents are state: they are in [StateView] and survive a
// [World.Load], and a reset of the run clears them unless the store is [PerWorld].
//
// A message is encoded when it is set, so reusing the value afterwards changes nothing queued.
type Timers[T any] struct {
	s *timerStore
}

// NewTimers registers a timer store of T under the wire name name. It takes PerWorld.
func NewTimers[T any](reg *Registry, name string, opts ...Option) Timers[T] {
	entry := register[T](reg, name, KindTimers, opts)
	w := reg.w
	s := &timerStore{w: w, entry: entry}

	if w.byName[name] == entry {
		w.timers = append(w.timers, s)
	}

	return Timers[T]{s: s}
}

// After sets msg to come due delay ticks after ctx.Tick. A delay of 0 counts as 1, so a message
// set while due messages are being fired never fires in the same pass.
func (tm Timers[T]) After(ctx *Context, delay TickNum, msg T) {
	s := tm.s
	s.w.checkWritable("Timers.After")

	item := TimerItem{FireTick: ctx.Tick + max(delay, 1), Seq: s.nextSeq, Payload: encode(s.entry, nil, &msg)}
	s.nextSeq++
	s.insert(item)
}

// Fire yields, and removes, every message due by ctx.Tick, ordered by the tick it came due and
// then by the order it was set in. A loop that stops early leaves the rest queued.
func (tm Timers[T]) Fire(ctx *Context) iter.Seq[T] {
	s := tm.s

	return func(yield func(T) bool) {
		s.w.checkWritable("Timers.Fire")

		for len(s.items) > 0 && s.items[0].FireTick <= ctx.Tick {
			item := s.items[0]
			s.items[0] = TimerItem{}
			s.items = s.items[1:]

			if !yield(decode[T](s.entry, item.Payload)) {
				return
			}
		}
	}
}

// Len returns how many messages are queued.
func (tm Timers[T]) Len() int {
	return len(tm.s.items)
}

// TimerItem is one queued timer message, as [TimersView] hands it out and [TimersLoader] takes it.
type TimerItem struct {
	// FireTick is the tick the message comes due.
	FireTick TickNum
	// Seq is the message's number in the order its store's messages were set, which orders
	// messages due at the same tick.
	Seq uint64
	// Payload is the message encoded with its type's codec.
	Payload []byte
}

func (it TimerItem) compare(other TimerItem) int {
	return cmp.Or(cmp.Compare(it.FireTick, other.FireTick), cmp.Compare(it.Seq, other.Seq))
}

// timerStore holds one timer store's messages, ordered by fire tick and then by sequence number.
type timerStore struct {
	w       *World
	entry   *SchemaEntry
	items   []TimerItem
	nextSeq uint64
}

func (s *timerStore) insert(item TimerItem) {
	i, _ := slices.BinarySearchFunc(s.items, item, TimerItem.compare)
	s.items = slices.Insert(s.items, i, item)
}

func (s *timerStore) clearItems() {
	clear(s.items)
	s.items = s.items[:0]
}

// settleLoad orders what a Load appended and checks that no two messages share a number.
func (s *timerStore) settleLoad() error {
	slices.SortFunc(s.items, TimerItem.compare)

	seqs := make([]uint64, len(s.items))
	for i := range s.items {
		seqs[i] = s.items[i].Seq
	}

	slices.Sort(seqs)

	s.nextSeq = 0

	for i, seq := range seqs {
		if i > 0 && seq == seqs[i-1] {
			return errorf(ErrInvalidState, "timers %s hold two messages numbered %d", s.entry.Name, seq)
		}

		s.nextSeq = seq + 1
	}

	return nil
}
