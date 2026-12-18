package sync

import (
	"github.com/argus-labs/world-engine/world"
)

// Baseline returns the session's baseline as of the last built tick: every row and var it
// may see, as one or more ServerMessage values holding Baseline parts, to be sent in order. The
// session's frames from the next tick on continue from it with no gap and no repeat.
//
// It must be called between ticks. A session needs one before its first frame, and may be sent
// another at any boundary: that is how a transport brings back a client it had to stop feeding.
// The returned slices are the caller's.
func (b *Builder) Baseline(id SessionID) ([][]byte, error) {
	s := b.byID[id]
	if s == nil {
		return nil, ErrUnknownSession
	}

	if b.view.Tick() != b.tick {
		return nil, ErrBuildPending
	}

	w := baselineWriter{tick: b.tick, body: b.baseline}
	w.start()

	for _, t := range b.tables {
		b.stage.reset()

		for i := range t.view.Len() {
			e, ptr := t.view.Row(i)
			if !b.sees(s, t, e) {
				continue
			}

			b.stage.key(e)
			b.stage.encode(t.codec, ptr)

			if len(w.body)+len(b.stage.rows) >= b.chunk {
				w.body = appendTable(w.body, tagBaselineTables, t.typeID, &b.stage)
				w.cut(true)
				b.stage.reset()
			}
		}

		if !b.stage.empty() {
			w.body = appendTable(w.body, tagBaselineTables, t.typeID, &b.stage)
		}
	}

	for _, sg := range b.singles {
		v := b.view.Var(sg.index)
		w.body = appendSingleton(w.body, tagBaselineSingletons, sg.typeID, sg.codec, v.Ptr())
	}

	w.cut(false)

	if s.updates != nil {
		clear(s.updates.pending)
	}
	// A single large row can exceed the part limit. Don't retain a
	// one-off oversized allocation between connections.
	if cap(w.body)/2 <= b.chunk {
		b.baseline = w.body[:0]
	}

	return w.parts, nil
}

// sees reports whether the session holds e's row of table t.
func (b *Builder) sees(s *session, t *table, e world.Entity) bool {
	info := b.info(e)
	if info == nil {
		return false
	}

	if t.owner {
		return info.owner == s.ident.id
	}

	return s.all || s.set.Has(info.root)
}

// baselineWriter cuts a baseline into ServerMessage values.
type baselineWriter struct {
	tick  world.TickNum
	body  []byte
	parts [][]byte
}

func (w *baselineWriter) start() {
	w.body = appendVarint(w.body[:0], tagBaselineTick, uint64(w.tick))
}

// cut closes the part in hand and starts the next.
func (w *baselineWriter) cut(more bool) {
	if more {
		w.body = appendVarint(w.body, tagBaselineMore, 1)
	}

	msg := make([]byte, 0, headRoom+len(w.body))
	msg = appendHead(msg, tagMessageBaseline, len(w.body))
	w.parts = append(w.parts, append(msg, w.body...))

	w.start()
}
