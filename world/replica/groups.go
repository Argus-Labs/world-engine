package replica

import (
	"slices"

	"github.com/argus-labs/world-engine/world"
)

// Membership says which groups each connected identity hears. An identity that hears a group
// receives what the group would receive if it were connected: the Owner rows of the entities it
// owns and the events sent To it.
type Membership interface {
	// Groups returns the groups viewer hears in the shard's current state. The builder copies
	// what it needs before the next call, so an implementation may reuse the same storage. An
	// identity that is not a group is ignored, and so is a repeat.
	Groups(viewer world.Identity) []world.Identity
}

// WithMembership sets who hears which group. Without it nobody hears any.
func WithMembership(m Membership) Option {
	return func(b *Builder) {
		b.membership = m
	}
}

// resolve appends to dst the record of each group in ids, creating it on first use. It drops
// identities that are not groups, and repeats.
func (b *Builder) resolve(dst []*identity, ids []world.Identity) []*identity {
	for _, id := range ids {
		if _, ok := id.Group(); !ok {
			continue
		}

		if g := b.identityOf(id); !slices.Contains(dst, g) {
			dst = append(dst, g)
		}
	}

	return dst
}

// regroup reads p's groups and applies them at once. Nothing is sent for the change: the caller
// is about to send p's sessions a baseline.
func (b *Builder) regroup(p *identity) {
	if b.membership == nil {
		return
	}

	p.next = b.resolve(p.next[:0], b.membership.Groups(p.id))

	for _, g := range p.next {
		if !slices.Contains(p.hears, g) {
			g.hearers++
		}
	}

	for _, g := range p.hears {
		if !slices.Contains(p.next, g) {
			b.unhear(g)
		}
	}

	p.hears, p.next = p.next, p.hears
}

// unhear takes one hearer from g, and forgets g when it has none left.
func (b *Builder) unhear(g *identity) {
	if g.hearers--; g.hearers == 0 {
		b.forget(g)
	}
}

// forget drops an identity nobody hears. Its rows are then skipped like an offline player's, and
// an entity's cached route to it is emptied, so a record made for it later is found again.
func (b *Builder) forget(id *identity) {
	delete(b.idents, id.id)

	if id.link != nil {
		id.link.online = nil
	}

	if !id.group {
		b.viewers = slices.DeleteFunc(b.viewers, func(v *identity) bool { return v == id })
	}
}

// readGroups asks for each viewer's groups after the tick. It runs before any row is routed, so
// a group that gets its first hearer this tick is online when its rows and events are encoded. A
// group's hearers drop only in buildPrivates, after the frames are built.
func (b *Builder) readGroups() {
	if b.membership == nil {
		return
	}

	for _, p := range b.viewers {
		p.next = b.resolve(p.next[:0], b.membership.Groups(p.id))

		for _, g := range p.next {
			if !slices.Contains(p.hears, g) {
				g.hearers++
				b.change(g).joined = true
			}
		}

		for _, g := range p.hears {
			if !slices.Contains(p.next, g) {
				b.change(g).left = true
			}
		}
	}
}

func (b *Builder) change(g *identity) *identity {
	if !g.joined && !g.left {
		b.changed = append(b.changed, g)
	}

	return g
}

// The steps of Build mark where a changed group's own bytes hold its events and its deletes: a
// joiner copies the events and a leaver the deletes.

func (b *Builder) markUpserted() {
	for _, g := range b.changed {
		g.events.from = len(g.own)
	}
}

func (b *Builder) markEmitted() {
	for _, g := range b.changed {
		g.events.to = len(g.own)
		g.deletes.from = len(g.own)
	}
}

func (b *Builder) markDeleted() {
	for _, g := range b.changed {
		g.deletes.to = len(g.own)
	}
}

// buildPrivates builds the private part of every viewer, then lets go of the groups each one
// left.
func (b *Builder) buildPrivates() {
	if len(b.changed) > 0 {
		b.changeGroups()
	}

	for _, p := range b.viewers {
		p.private = b.buildPrivate(p)

		for _, g := range p.hears {
			if !slices.Contains(p.next, g) {
				b.unhear(g)
			}
		}

		p.hears, p.next = p.next, p.hears
	}

	for _, g := range b.changed {
		g.joined, g.left = false, false
	}

	clear(b.changed)
	b.changed = b.changed[:0]
}

// changeGroups walks the Owner tables once for every group somebody joined or left this tick. A
// group's entered is every row it owns, at the value clients hold; its removed is the key of each.
func (b *Builder) changeGroups() {
	for _, g := range b.changed {
		g.entered, g.removed = g.entered[:0], g.removed[:0]
	}

	for _, t := range b.tables {
		if t.owner {
			b.changeGroupTable(t)
		}
	}
}

// changeGroupTable adds one Owner table's rows to the entered and removed of each changed group.
func (b *Builder) changeGroupTable(t *table) {
	for _, g := range b.changed {
		g.batch.reset()
		g.leaving.reset()
	}

	for i, e := range t.view.Entities() {
		g := b.ownerOf(e)
		if g == nil {
			continue
		}

		if g.joined {
			b.stageHeld(&g.batch, t, e, i)
		}

		if g.left {
			g.leaving.key(e)
		}
	}

	for _, g := range b.changed {
		if !g.batch.empty() {
			g.entered = appendTable(g.entered, tagFrameUpserts, t.typeID, &g.batch)
		}

		if !g.leaving.empty() {
			g.removed = appendTable(g.removed, tagFrameDeletes, t.typeID, &g.leaving)
		}
	}
}

// buildPrivate returns p's private part of this tick: its own bytes, then what it takes from each
// group. p.hears is what p heard before the tick and p.next what it hears after it.
//
//   - A group it heard before and hears now: the group's whole part.
//   - A group it hears only now: every row the group owns, and the group's events.
//   - A group it heard only before: the key of every row the group owns, and the group's deletes.
//
// A client applies a frame's sections in field-number order whatever order they arrive in, so the
// order of the pieces does not matter. A delete of a row the client never held is harmless.
func (b *Builder) buildPrivate(p *identity) []byte {
	if len(p.hears) == 0 && len(p.next) == 0 {
		return p.own
	}

	p.buffer = append(p.buffer[:0], p.own...)

	for _, g := range p.next {
		if slices.Contains(p.hears, g) {
			p.buffer = append(p.buffer, g.own...)
		} else {
			p.buffer = append(p.buffer, g.entered...)
			p.buffer = append(p.buffer, g.own[g.events.from:g.events.to]...)
		}
	}

	for _, g := range p.hears {
		if !slices.Contains(p.next, g) {
			p.buffer = append(p.buffer, g.removed...)
			p.buffer = append(p.buffer, g.own[g.deletes.from:g.deletes.to]...)
		}
	}

	return p.buffer
}
