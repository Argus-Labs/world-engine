package sync

import (
	"github.com/argus-labs/world-engine/world"
)

// A viewer with a custom interest receives the public rows selected by the
// roots it saw before the tick and the roots it sees now.

type span struct {
	from, to int
}

// Resolve the root once while recording an item. Every viewer filters by
// that root, and a delete still needs the original entity as its key.
type taped struct {
	entity world.Entity
	root   world.Entity
	at     span
}

// tapedGroup is the rows of one table, the keys of one table's deletes, or the events of one type.
type tapedGroup struct {
	typeID uint32
	// items is the group's range in tape.items.
	items span
	// about is set for the events of a type declared with About.
	about bool
}

// tape records where the shared body holds each public row and event of the tick, so that a
// session with an interest of its own can copy the ones it may see without encoding them again.
// It is recorded only while such a session is connected.
type tape struct {
	index   batchIndex
	items   []taped
	upserts []tapedGroup
	deletes []tapedGroup
	events  []tapedGroup
	// singles is where the shared body holds the tick's singleton changes.
	singles span
	// views indexes candidate public bodies by the extent of their new set.
	// Collisions only cost another build. Both sets must match before sharing.
	views map[int]*session

	// Scratch for deletes caused by a change of interest.
	leaving batch
	removed []byte
}

func (t *tape) reset() {
	t.items, t.upserts, t.deletes, t.events = t.items[:0], t.upserts[:0], t.deletes[:0], t.events[:0]
	t.singles = span{}
}

// Only the shared batch needs an index, and only for filtered viewers.
// A key identifies a row or a delete. An end marks a row or event payload.
type batchIndex struct {
	keys []world.Entity
	ends []int
}

func (ix *batchIndex) start(i int) int {
	if i == 0 {
		return 0
	}

	return ix.ends[i-1]
}

func (b *Builder) startBatch() {
	b.stage.reset()

	if b.sets > 0 {
		ix := &b.tape.index
		ix.keys, ix.ends = ix.keys[:0], ix.ends[:0]
		b.stage.index = ix
	}
}

// recordTable records the staged rows or keys of a Public table in the shared body.
func (b *Builder) recordTable(tbl *table, tag byte) {
	t, ix := &b.tape, &b.tape.index
	first := len(t.items)
	base := len(b.shared) - len(b.stage.rows)
	rows := len(ix.ends) > 0

	for i, e := range ix.keys {
		info := b.info(e)
		if info == nil {
			continue
		}

		item := taped{entity: e, root: info.root}
		if rows {
			item.at = span{base + ix.start(i), base + ix.ends[i]}
		}

		t.items = append(t.items, item)
	}

	group := tapedGroup{typeID: tbl.typeID, items: span{first, len(t.items)}}
	if tag == tagFrameUpserts {
		t.upserts = append(t.upserts, group)
	} else {
		t.deletes = append(t.deletes, group)
	}
}

// recordEvents records the staged events of one type in the shared body.
func (b *Builder) recordEvents(typeID uint32, events *world.EventBatch) {
	t, ix := &b.tape, &b.tape.index
	first := len(t.items)
	base := len(b.shared) - len(b.stage.rows)
	about := events.Entry.About

	for i := range ix.ends {
		item := taped{at: span{base + ix.start(i), base + ix.ends[i]}}
		if about != nil {
			info := b.info(about(events.At(i)))
			if info == nil {
				continue
			}

			item.root = info.root
		}

		t.items = append(t.items, item)
	}

	t.events = append(t.events, tapedGroup{typeID: typeID, items: span{first, len(t.items)}, about: about != nil})
}

// buildSets builds the public part of every session whose interest is not Everything.
func (b *Builder) buildSets(cs *world.ChangeSet) {
	if b.tape.views == nil {
		b.tape.views = make(map[int]*session)
	}

	for _, s := range b.sessions {
		if s.all {
			continue
		}

		s.next.copyFrom(s.interest.Visible(s.ident.id))

		// Budgeted views have independent history even when their visible sets match.
		if s.updates != nil {
			b.queueUpdates(s, cs)
			s.public = b.buildSet(s, cs)

			continue
		}

		key := len(s.next.gens)
		if other := b.tape.views[key]; other != nil && other.set.same(&s.set) && other.next.same(&s.next) {
			s.public = other.public
			continue
		}

		s.public = b.buildSet(s, cs)
		b.tape.views[key] = s
	}

	clear(b.tape.views)
}

// buildSet writes one session's public part. With before the set its interest held when the tick
// started and after the set it holds now, the session
//   - is sent every row that travels this tick whose root is in both sets;
//   - is sent, whether or not it changed, every row whose root is in after only;
//   - is told to delete every row whose root is in before only, and every row that is gone whose
//     root was in before;
//   - is sent an event with About when the entity's root is in either set.
func (b *Builder) buildSet(s *session, cs *world.ChangeSet) []byte {
	changed := !s.next.same(&s.set)

	buf := appendVarint(s.buffer[:0], tagFrameTick, uint64(cs.Tick))
	if cs.Reset {
		buf = appendVarint(buf, tagFrameReset, 1)
	}

	if changed {
		buf = b.changeInterest(s, buf)
	}

	buf = b.copyRows(s, buf)
	if s.updates != nil {
		buf = b.flushUpdates(s, cs.Tick, buf)
	}

	buf = append(buf, b.shared[b.tape.singles.from:b.tape.singles.to]...)
	buf = b.copyEvents(s, buf)
	buf = b.copyDeletes(s, buf)

	if changed {
		buf = append(buf, b.tape.removed...)
	}

	s.buffer = buf

	return buf
}

// changeInterest scans each table once for both newly visible and departing
// rows. Keep the deletes until after events so a client observes them last.
func (b *Builder) changeInterest(s *session, buf []byte) []byte {
	leaving := &b.tape.leaving
	b.tape.removed = b.tape.removed[:0]

	for _, t := range b.tables {
		if t.owner {
			continue
		}

		b.stage.reset()
		leaving.reset()

		for i, e := range t.view.Entities() {
			info := b.info(e)
			if info == nil {
				continue
			}

			before, after := s.set.Has(info.root), s.next.Has(info.root)
			if before == after {
				continue
			}

			if before {
				leaving.key(e)
				continue
			}

			b.stageVisible(t, e, i)
		}

		if !b.stage.empty() {
			buf = appendTable(buf, tagFrameUpserts, t.typeID, &b.stage)
		}

		if !leaving.empty() {
			b.tape.removed = appendTable(b.tape.removed, tagFrameDeletes, t.typeID, leaving)
		}
	}

	return buf
}

// copyRows copies the tick's public rows whose root the session saw before the tick and sees
// after it. Rows whose root it sees only now are sent by changeInterest.
func (b *Builder) copyRows(s *session, buf []byte) []byte {
	for _, group := range b.tape.upserts {
		b.stage.reset()

		for _, item := range b.tape.items[group.items.from:group.items.to] {
			if s.set.Has(item.root) && s.next.Has(item.root) {
				if s.updates != nil && s.updates.deferRow(group.typeID, item) {
					continue
				}

				b.stage.key(item.entity)
				b.stage.frame(b.shared[item.at.from:item.at.to])
			}
		}

		if !b.stage.empty() {
			buf = appendTable(buf, tagFrameUpserts, group.typeID, &b.stage)
		}
	}

	return buf
}

// copyDeletes copies the keys of the rows that are gone and whose root the session saw before
// the tick.
func (b *Builder) copyDeletes(s *session, buf []byte) []byte {
	for _, group := range b.tape.deletes {
		b.stage.reset()

		for _, item := range b.tape.items[group.items.from:group.items.to] {
			if s.set.Has(item.root) {
				b.stage.key(item.entity)
			}
		}

		if !b.stage.empty() {
			buf = appendTable(buf, tagFrameDeletes, group.typeID, &b.stage)
		}
	}

	return buf
}

// copyEvents copies the tick's events the session may see: all of a type with no About, and of a
// type with About the ones about an entity whose root the session saw before the tick or sees
// after it. An event about an entity the builder never saw alive, because it was spawned and
// destroyed inside the tick, has no root to go by and is not sent to such a session.
func (b *Builder) copyEvents(s *session, buf []byte) []byte {
	for _, group := range b.tape.events {
		b.stage.reset()

		for _, item := range b.tape.items[group.items.from:group.items.to] {
			if group.about && !s.set.Has(item.root) && !s.next.Has(item.root) {
				continue
			}

			b.stage.frame(b.shared[item.at.from:item.at.to])
		}

		if !b.stage.empty() {
			buf = appendEvents(buf, group.typeID, &b.stage)
		}
	}

	return buf
}
