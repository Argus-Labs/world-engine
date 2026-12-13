package cardinal

import (
	"bytes"
	"math"
	"math/bits"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/ecs"
	syncstate "github.com/argus-labs/world-engine/pkg/cardinal/sync"
	"github.com/vmihailenco/msgpack/v5"
)

// The publisher keeps every reader's replica equal to its slice of the world. Three nouns:
//
//   - An entry is what is true about one entity lifetime: its record, encoded once, and the
//     policy that says who may view it and who has authority. Entries are immutable.
//   - A commit is the tick's transitions (each dirty entity's old entry and new entry), captured
//     once at Commit and dispatched before the tick's client events, followed by stream opens and
//     closes at Settle.
//   - What a reader holds is not stored. An open reader held an entity exactly when the entity's
//     previous entry gave it access, so a transition carries everything the fold needs.
//
// Each reader that has a stream holds a slot, so an audience is a bitset over slots. The tick
// goroutine owns all of it; see snapshotSyncSubscribers for the one place that reads the service.

type syncEntry struct {
	id       syncstate.ID
	revision uint64
	values   []syncstate.Value  // the state, compared by value, in ascending component index
	record   msgpack.RawMessage // the same state as a sync.Record, encoded once for every reader
	policy   *syncPolicy
}

func (e *syncEntry) ref() syncstate.Ref { return syncstate.RefOf(e.id) }

// syncTransition is one entity's tick transition. It carries the entry it replaces, so what each
// reader held before is derived from it and no per-reader rows are stored.
type syncTransition struct {
	old, now *syncEntry // nil: no entry
	// patch moves a reader holding old to now, encoded once for every such reader. It is set
	// when now is a later revision of the same lifetime.
	patch msgpack.RawMessage
}

type syncPublisher struct {
	admit       func(string) bool // nil until EnableSync: nothing is tracked or sent
	admitted    map[string]bool   // per-tick cached admission verdicts (cleared at Begin and Commit)
	components  map[ecs.ComponentID]syncstate.ComponentSchema
	wireCIDs    []ecs.ComponentID // synced ComponentIDs sorted in contract wire-index order; nil until built
	marker      ecs.ComponentID
	group       ecs.ComponentID
	viewers     ecs.ComponentID
	authorities ecs.ComponentID
	fingerprint string

	dirty       indexSet              // entity table indices whose synced components or access lists changed
	dirtyGroups map[EntityID]struct{} // full entity IDs whose sync.Group changed or was destroyed
	groupsReset bool                  // true on init or after world reset/restore: rescan sync.Group entities once

	entries         []*syncEntry // by entity table index
	pos             []int        // by entity table index: its index in its policy's entities
	groups          map[EntityID]*syncGroup
	policies        map[string]*syncPolicy
	publicPolicy    *syncPolicy
	ownerPolicies   map[string]*syncPolicy
	serial          uint64
	roster          syncRoster
	streams         uint64      // the last stream number given to a reader
	deltas          []syncDelta // by slot: the commit being dispatched; see emptyDeltas
	reconcileList   []syncSubscription
	snapshotPlayers []string
}

func (p *syncPublisher) enabled() bool { return p != nil && p.admit != nil }

// isAdmitted returns EnableSync's verdict for player, cached for the current phase of the tick.
func (p *syncPublisher) isAdmitted(player string) bool {
	if allowed, known := p.admitted[player]; known {
		return allowed
	}

	allowed := p.admit(player)
	p.admitted[player] = allowed

	return allowed
}

func (p *syncPublisher) entryAt(idx uint32) *syncEntry {
	if uint64(idx) < uint64(len(p.entries)) {
		return p.entries[idx]
	}

	return nil
}

func (p *syncPublisher) entry(n EntityID) *syncEntry {
	return p.entryAt(ecs.EntityIndex(n))
}

// put is the only writer of entries, so it is the only writer of policy.entities.
func (p *syncPublisher) put(idx uint32, now *syncEntry) {
	for uint64(len(p.entries)) <= uint64(idx) {
		p.entries = append(p.entries, nil)
		p.pos = append(p.pos, 0)
	}

	old := p.entries[idx]
	if old != nil && (now == nil || now.policy != old.policy) {
		list, i := old.policy.entities, p.pos[idx]
		last := list[len(list)-1]
		list[i], p.pos[last] = last, i
		old.policy.entities = list[:len(list)-1]
	}

	if now != nil && (old == nil || now.policy != old.policy) {
		p.pos[idx] = len(now.policy.entities)
		now.policy.entities = append(now.policy.entities, idx)
	}

	p.entries[idx] = now
}

// observe records which entity indices or group entities to look at again. It runs inside ECS
// writes, so it reads nothing from the world.
func (p *syncPublisher) observe(m ecs.Mutation) {
	if p.admit == nil {
		return
	}

	switch m.Kind {
	case ecs.Reset:
		for idx, e := range p.entries {
			if e != nil {
				p.dirty.add(uint32(idx))
			}
		}

		p.groupsReset = true
	case ecs.Created:
		p.dirty.add(ecs.EntityIndex(m.Entity))
	case ecs.Destroyed:
		p.dirty.add(ecs.EntityIndex(m.Entity))

		if _, held := p.groups[m.Entity]; held {
			p.dirtyGroups[m.Entity] = struct{}{}
		}
	case ecs.ComponentSet, ecs.ComponentAdded, ecs.ComponentRemoved:
		if m.Component == p.group {
			p.dirtyGroups[m.Entity] = struct{}{}
			return
		}

		_, tracked := p.components[m.Component]
		if !tracked && m.Component != p.marker && m.Component != p.viewers && m.Component != p.authorities {
			return
		}

		p.dirty.add(ecs.EntityIndex(m.Entity))
	}
}

// lifetime returns the lifetime of a synced entity: alive, with the sync.Entity marker.
func (p *syncPublisher) lifetime(w *World, n EntityID) (syncstate.ID, bool) {
	e := w.Entity(n)
	if !e.Alive() || !e.Has[syncstate.Entity]() {
		return syncstate.ID{}, false
	}

	return e.SyncID(), true
}

// capture builds the tick's transitions for every dirty entity index whose entry differs from its
// last published one. Marking too much dirty is always safe: an equal entry publishes nothing.
func (p *syncPublisher) capture(w *World) []syncTransition {
	p.refreshGroups(w)

	indices := p.dirty.take()
	if len(indices) == 0 {
		return nil
	}

	slices.Sort(indices)

	var out []syncTransition

	for _, idx := range indices {
		old := p.entryAt(idx)

		var (
			id     syncstate.ID
			synced bool
		)

		liveEntity, alive := w.world.LiveEntityAt(idx)
		if alive {
			id, synced = p.lifetime(w, liveEntity)
		}

		if old != nil && (!synced || id != old.id) { // gone or replaced
			out = append(out, syncTransition{old: old})

			p.put(idx, nil)

			old = nil
		}

		if !synced {
			continue
		}

		now := p.read(w, liveEntity, id, old)

		t := syncTransition{old: old, now: now}
		switch {
		case old == nil:
			now.revision = 1
		case !sameState(old, now):
			now.revision = old.revision + 1
			t.patch = encodePatch(old, now)
		case old.policy == now.policy:
			continue // nothing changed: one pointer comparison
		default:
			now.revision, now.record = old.revision, old.record // only access changed
		}

		if now.record == nil {
			now.record = encodeRecord(now)
		}

		p.put(idx, now)

		out = append(out, t)
	}

	return out
}

// read builds the entry of one synced entity: its synced components in contract wire order and its
// access policy.
func (p *syncPublisher) read(w *World, n EntityID, id syncstate.ID, old *syncEntry) *syncEntry {
	if p.wireCIDs == nil {
		p.indexComponents()
	}

	now := &syncEntry{
		id:     id,
		policy: p.policyOf(readLists(w, n), old),
	}

	err := w.world.ReadObserved(n, p.wireCIDs, func(i int, data []byte) {
		now.values = append(now.values, syncstate.Value{
			Component: uint16(i), //nolint:gosec // bounded in indexComponents
			Data:      data,
		})
	})
	if err != nil {
		panic(err)
	}

	return now
}

// indexComponents orders synced ComponentIDs by component name in byte order, matching
// Contract.CanonicalJSON. A component's position in wireCIDs is its wire index.
func (p *syncPublisher) indexComponents() {
	if len(p.components) > math.MaxUint16+1 {
		panic("sync supports at most 65536 synced components")
	}

	type pair struct {
		cid  ecs.ComponentID
		name string
	}

	ordered := make([]pair, 0, len(p.components))
	for cid, c := range p.components {
		ordered = append(ordered, pair{cid: cid, name: c.Name})
	}

	slices.SortFunc(ordered, func(a, b pair) int { return strings.Compare(a.name, b.name) })

	p.wireCIDs = make([]ecs.ComponentID, len(ordered))
	for i, item := range ordered {
		p.wireCIDs[i] = item.cid
	}
}

func sameValue(x, y syncstate.Value) bool {
	return x.Component == y.Component && bytes.Equal(x.Data, y.Data)
}

func sameState(a, b *syncEntry) bool {
	return slices.EqualFunc(a.values, b.values, sameValue)
}

// encodeRecord encodes an entry's record once. Every reader's frame copies these bytes.
func encodeRecord(e *syncEntry) msgpack.RawMessage {
	return syncstate.AppendRecord(nil, syncstate.Record{
		Ref: e.ref(), Revision: e.revision, Components: e.values,
	})
}

// encodePatch encodes what moves a reader from old to now, two revisions of one lifetime: every
// component now has that old lacks or holds with different data, and every component old has that
// now lacks.
func encodePatch(old, now *syncEntry) msgpack.RawMessage {
	patch := syncstate.Patch{Ref: now.ref(), Revision: now.revision}

	i, j := 0, 0
	for i < len(old.values) || j < len(now.values) {
		switch {
		case j == len(now.values) || i < len(old.values) && old.values[i].Component < now.values[j].Component:
			patch.Dropped = append(patch.Dropped, old.values[i].Component)
			i++
		case i == len(old.values) || now.values[j].Component < old.values[i].Component:
			patch.Changed = append(patch.Changed, now.values[j])
			j++
		default:
			if !sameValue(old.values[i], now.values[j]) {
				patch.Changed = append(patch.Changed, now.values[j])
			}

			i, j = i+1, j+1
		}
	}

	return syncstate.AppendPatch(nil, patch)
}

// sweep drops policies no entry uses. It runs at Settle, after dispatch completes.
func (p *syncPublisher) sweep() {
	for key, pol := range p.policies {
		if len(pol.entities) == 0 {
			delete(p.policies, key)

			if pol == p.publicPolicy {
				p.publicPolicy = nil
			}

			if pol.singleOwner != "" {
				delete(p.ownerPolicies, pol.singleOwner)
			}
		}
	}
}

// seat gives a player a slot and computes that one bit in every group and policy.
func (p *syncPublisher) seat(player string) int {
	r := &p.roster
	if s, ok := r.slotOf[player]; ok {
		r.cooling = slices.DeleteFunc(r.cooling, func(c int) bool { return c == s })
		return s
	}

	s := len(r.readers)
	if len(r.free) > 0 {
		s, r.free = r.free[len(r.free)-1], r.free[:len(r.free)-1]
	} else {
		r.readers = append(r.readers, syncReader{})
	}

	r.readers[s].player, r.slotOf[player] = player, s
	for _, g := range p.groups {
		_, member := g.members[player]
		g.mask.put(s, member)
	}

	for _, pol := range p.policies {
		pol.bind(s, player)
	}

	return s
}

// judge decides a command at target, by what the server last told its clients.
func (p *syncPublisher) judge(sender string, admitted bool, target syncstate.ID) Reason {
	e := p.entry(EntityID(target.Entity))
	if e == nil || e.id != target || !admitted {
		return StaleTarget
	}

	switch p.access(e.policy, sender) {
	case syncstate.None:
		return StaleTarget // never reveal an entity the sender cannot see
	case syncstate.View:
		return NoAuthority
	case syncstate.Authority:
	}

	return ""
}

// -------------------------------------------------------------------------------------------------
// The fold
// -------------------------------------------------------------------------------------------------

// syncDelta is what one reader is told about one commit.
type syncDelta struct {
	records []msgpack.RawMessage // whole entities, for lifetimes the reader starts to hold
	patches []msgpack.RawMessage // changes to lifetimes the reader already holds
	removed []syncstate.Ref
	access  []syncstate.Grant
}

func (d *syncDelta) empty() bool {
	return len(d.records)+len(d.patches)+len(d.removed)+len(d.access) == 0
}

// fold works out who is told what for one commit; deltas is indexed by slot. A transition costs
// one pass over the words of open slots, plus its deliveries.
func (p *syncPublisher) fold(commit []syncTransition, deltas []syncDelta) {
	for _, t := range commit {
		if t.old != nil && t.now != nil && t.old.id == t.now.id &&
			t.old.policy == t.now.policy && t.patch != nil {
			for w, open := range p.roster.live {
				if open == 0 {
					continue
				}

				hold, _ := t.now.policy.words(w)
				for m := hold & open; m != 0; m &= m - 1 {
					d := &deltas[w<<6+bits.TrailingZeros64(m)]
					d.patches = append(d.patches, t.patch)
				}
			}

			continue
		}

		for w, open := range p.roster.live {
			if open != 0 {
				foldWord(t, w, open, deltas)
			}
		}
	}
}

// foldWord is the table of who gets a record and who gets a patch, for one word of slots. A
// reader that holds a lifetime has received every one of its revisions, so one patch against
// old is right for every reader that held old.
func foldWord(t syncTransition, w int, open uint64, deltas []syncDelta) {
	var h0, a0, h1, a1 uint64 // held before, authority before, holds now, authority now
	if t.old != nil {
		h0, a0 = t.old.policy.words(w)
	}

	if t.now != nil {
		h1, a1 = t.now.policy.words(w)
	}

	h0, a0, h1, a1 = h0&open, a0&open, h1&open, a1&open

	removed, record, grant := h0, h1, h1 // a despawn, a spawn, or one lifetime replacing another

	var patch uint64

	if t.old != nil && t.now != nil && t.old.id == t.now.id {
		removed = h0 &^ h1 // lost view
		record = h1 &^ h0  // gained view: the whole entity

		if t.patch != nil {
			patch = h1 & h0 // kept view: only what changed
		}

		grant = h1&^h0 | h1&(a0^a1) // gained view, promoted or demoted
	}

	for m := removed | record | patch | grant; m != 0; m &= m - 1 {
		bit := m & -m

		d := &deltas[w<<6+bits.TrailingZeros64(m)]
		if removed&bit != 0 {
			d.removed = append(d.removed, t.old.ref())
		}

		if record&bit != 0 {
			d.records = append(d.records, t.now.record)
		}

		if patch&bit != 0 {
			d.patches = append(d.patches, t.patch)
		}

		if grant&bit != 0 {
			access := syncstate.View
			if a1&bit != 0 {
				access = syncstate.Authority
			}

			d.access = append(d.access, syncstate.Grant{Ref: t.now.ref(), Access: access})
		}
	}
}

// baseline is the same question asked of every current entry, for one slot.
func (p *syncPublisher) baseline(s int) syncDelta {
	var d syncDelta

	bit := uint64(1) << (s & 63)

	for _, e := range p.entries {
		if e == nil {
			continue
		}

		hold, auth := e.policy.words(s >> 6)
		if hold&bit == 0 {
			continue
		}

		access := syncstate.View
		if auth&bit != 0 {
			access = syncstate.Authority
		}

		d.records = append(d.records, e.record)
		d.access = append(d.access, syncstate.Grant{Ref: e.ref(), Access: access})
	}

	return d
}
