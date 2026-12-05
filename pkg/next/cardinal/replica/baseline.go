package replica

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Baseline returns the session's baseline as of the last built tick: every row and singleton it
// may see, as one or more ServerMessage values holding Baseline parts, to be sent in order. The
// session's frames from the next tick on continue from it with no gap and no repeat.
//
// It must be called between ticks. A session needs one before its first frame, and may be sent
// another at any boundary: that is how a transport brings back a client it had to stop feeding.
// The returned slices are the caller's.
//
// A row of a SyncEvery table is written with the value clients hold, which is the one last sent
// and may be older than the committed one. Every session then holds the same value for it, and
// the next flush is right for all of them.
func (b *Builder) Baseline(id SessionID) ([][]byte, error) {
	s := b.byID[id]
	if s == nil {
		return nil, ErrUnknownSession
	}

	if b.view.Tick() != b.tick {
		return nil, ErrBuildPending
	}

	w := baselineWriter{tick: b.tick}
	w.start()

	for _, t := range b.tables {
		b.stage.reset()

		for i := range t.view.Len() {
			e, ptr := t.view.Row(i)
			if !b.sees(s, t, e) {
				continue
			}

			b.stage.key(e)

			if held, ok := t.syncValue(e); ok {
				b.stage.raw(tagTableRows, held)
			} else {
				b.stage.encode(tagTableRows, t.codec, ptr)
			}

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
		_, ptr := b.view.Singleton(sg.index)
		w.body = appendSingleton(w.body, tagBaselineSingletons, sg.typeID, sg.codec, ptr)
	}

	w.cut(false)

	return w.parts, nil
}

// syncValue returns the value clients hold for e's row of a SyncEvery table.
func (t *table) syncValue(e cardinal.Entity) ([]byte, bool) {
	if t.sync == nil {
		return nil, false
	}

	return t.sync.value(e)
}

// sees reports whether the session holds e's row of table t.
func (b *Builder) sees(s *session, t *table, e cardinal.Entity) bool {
	info := b.info(e)
	if info == nil {
		return false
	}

	if t.owner {
		return info.ident == s.ident
	}

	return s.all || s.set.Has(info.root)
}

// baselineWriter cuts a baseline into ServerMessage values.
type baselineWriter struct {
	tick  cardinal.TickNum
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
