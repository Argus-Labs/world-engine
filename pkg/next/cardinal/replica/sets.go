package replica

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// This file is the slower path of a session whose interest is not Everything. Such a session
// cannot be handed the shared body: its public part is put together from the same encoded rows,
// one session at a time, by what its interest held before the tick and holds after it.

type span struct {
	from, to int
}

// taped is one row or event in the shared body: the entity that decides who may see it, and where
// its bytes are. For an event with no About the entity is zero.
type taped struct {
	entity cardinal.Entity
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
	items   []taped
	upserts []tapedGroup
	deletes []tapedGroup
	events  []tapedGroup
	// singles is where the shared body holds the tick's singleton changes.
	singles span
}

func (t *tape) reset() {
	t.items, t.upserts, t.deletes, t.events = t.items[:0], t.upserts[:0], t.deletes[:0], t.events[:0]
	t.singles = span{}
}

// table records the staged rows or keys of a Public table, which now end at end in the shared
// body.
func (t *tape) table(tbl *table, tag byte, stage *batch, end int) {
	first := len(t.items)
	base := end - len(stage.rows)
	rows := len(stage.ends) > 0

	for i, idx := range stage.idx {
		item := taped{entity: entityOf(idx, stage.gen[i])}
		if rows {
			item.at = span{base + stage.start(i), base + stage.ends[i]}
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

// emitted records the staged events of one type, which now end at end in the shared body.
func (t *tape) emitted(typeID uint32, events *cardinal.EventBatch, stage *batch, end int) {
	first := len(t.items)
	base := end - len(stage.rows)
	about := events.Entry.About

	for i := range stage.ends {
		item := taped{at: span{base + stage.start(i), base + stage.ends[i]}}
		if about != nil {
			item.entity = about(events.At(i))
		}

		t.items = append(t.items, item)
	}

	t.events = append(t.events, tapedGroup{typeID: typeID, items: span{first, len(t.items)}, about: about != nil})
}

// buildSets builds the public part of every session whose interest is not Everything.
func (b *Builder) buildSets(cs *cardinal.ChangeSet) {
	for _, s := range b.sessions {
		if s.all {
			continue
		}

		visible := s.interest.Visible(s.ident.id)
		s.next.copyFrom(visible)

		b.buildSet(s, cs)

		s.set, s.next = s.next, s.set
		// Entity IDs start again after a reset: nothing the set names is the same entity any more.
		if cs.Reset {
			s.set.Clear()
		}
	}
}

// buildSet writes one session's public part. With before the set its interest held when the tick
// started and after the set it holds now, the session
//   - is sent every row that travels this tick whose root is in both sets;
//   - is sent, whether or not it changed, every row whose root is in after only;
//   - is told to delete every row whose root is in before only, and every row that is gone whose
//     root was in before;
//   - is sent an event with About when the entity's root is in either set.
func (b *Builder) buildSet(s *session, cs *cardinal.ChangeSet) {
	changed := !s.next.same(&s.set)

	buf := appendVarint(s.public[:0], tagFrameTick, uint64(cs.Tick))
	if cs.Reset {
		buf = appendVarint(buf, tagFrameReset, 1)
	}

	if changed {
		buf = b.entering(s, buf)
	}

	buf = b.copyRows(s, buf)
	buf = append(buf, b.shared[b.tape.singles.from:b.tape.singles.to]...)
	buf = b.copyEvents(s, buf)
	buf = b.copyDeletes(s, buf)

	if changed {
		buf = b.leaving(s, buf)
	}

	s.public = buf
}

// entering sends the rows of every entity whose root the session's interest now holds and did
// not hold before, with the value clients hold.
func (b *Builder) entering(s *session, buf []byte) []byte {
	for _, t := range b.tables {
		if t.owner {
			continue
		}

		b.stage.reset()

		for i := range t.view.Len() {
			e, ptr := t.view.Row(i)

			info := b.info(e)
			if info == nil || !s.next.Has(info.root) || s.set.Has(info.root) {
				continue
			}

			b.stage.key(e)

			if held, ok := t.syncValue(e); ok {
				b.stage.raw(tagTableRows, held)
			} else {
				b.stage.encode(tagTableRows, t.codec, ptr)
			}
		}

		if !b.stage.empty() {
			buf = appendTable(buf, tagFrameUpserts, t.typeID, &b.stage)
		}
	}

	return buf
}

// leaving deletes the rows of every entity whose root the session's interest held and no longer
// holds. A row inserted this tick is listed too; the client ignores a delete for a row it does
// not hold.
func (b *Builder) leaving(s *session, buf []byte) []byte {
	for _, t := range b.tables {
		if t.owner {
			continue
		}

		b.stage.reset()

		for _, e := range t.view.Entities() {
			if info := b.info(e); info != nil && s.set.Has(info.root) && !s.next.Has(info.root) {
				b.stage.key(e)
			}
		}

		if !b.stage.empty() {
			buf = appendTable(buf, tagFrameDeletes, t.typeID, &b.stage)
		}
	}

	return buf
}

// copyRows copies the tick's public rows whose root the session saw before the tick and sees
// after it. Rows whose root it sees only now are sent by entering.
func (b *Builder) copyRows(s *session, buf []byte) []byte {
	for _, group := range b.tape.upserts {
		b.stage.reset()

		for _, item := range b.tape.items[group.items.from:group.items.to] {
			if info := b.info(item.entity); info != nil && s.set.Has(info.root) && s.next.Has(info.root) {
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
			if info := b.info(item.entity); info != nil && s.set.Has(info.root) {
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
			if group.about {
				info := b.info(item.entity)
				if info == nil || (!s.set.Has(info.root) && !s.next.Has(info.root)) {
					continue
				}
			}

			b.stage.frame(b.shared[item.at.from:item.at.to])
		}

		if !b.stage.empty() {
			buf = appendEvents(buf, group.typeID, &b.stage)
		}
	}

	return buf
}
