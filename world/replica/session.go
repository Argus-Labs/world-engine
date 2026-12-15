package replica

import (
	"cmp"
	"slices"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/world"
)

// SessionID names one connected session. IDs are never reused by a builder.
type SessionID uint64

// identity is a connected identity, or a group that at least one connected identity hears. Owner
// rows, To events and replies follow the identity, so they are encoded once for it however many
// sessions or hearers it has.
type identity struct {
	id world.Identity
	// group is set for a group. sessions counts a player's sessions, hearers a group's hearers.
	group    bool
	sessions int
	hearers  int
	link     *connection
	// own holds this tick's TickFrame fields that only this identity gets, in this order:
	// upserts, events, deletes, replies.
	own   []byte
	dirty bool
	// batch gathers this identity's part of the table or event type in hand.
	batch  batch
	opened bool

	// For a group. events and deletes are where own holds them in a tick somebody joined or left
	// the group. entered and removed are then built too: every row it owns, and every row's key.
	events, deletes  span
	joined, left     bool
	entered, removed []byte
	leaving          batch

	// For a connected identity. hears is the groups it heard after the last built tick; next is
	// where the groups of the tick in hand are read into. private is this tick's private part of
	// its sessions' frames, which is own itself unless it hears a group; buffer is its storage.
	hears, next     []*identity
	private, buffer []byte
}

// A connection lets all the owner's entities forget their cached route
// at once. After disconnect they can retain only this empty link.
type connection struct {
	online *identity
}

type session struct {
	id       SessionID
	ident    *identity
	interest Interest
	// all is set when interest is Everything: the session's public part is the shared body.
	all bool

	// set is what interest held after the last tick, and so what decides which public rows the
	// session holds. next is where the set of the tick in hand is read into.
	set, next EntitySet
	// public is this tick's filtered body. It can belong to another session.
	// Only buffer may be overwritten when this session builds its next frame.
	public, buffer []byte

	// queued holds the replies the transport made itself, for the next frame; sending holds the
	// ones the frame in hand carries.
	queued, sending []byte
	head            []byte
}

// entityInfo is what the builder remembers of a live entity. An entity destroyed in a tick keeps
// its entry until that tick's frames are built: the shard no longer knows who owned it, and its
// deletes and the events about it still have to be routed.
type entityInfo struct {
	// gen is the entity's generation, or zero when the builder knows no entity at this index.
	gen   uint32
	root  world.Entity
	owner world.Identity
	link  *connection
}

// Connect adds a session for identity and returns its ID. The session's first message is the
// Baseline taken now; its frames start with the next tick.
//
// It must be called between ticks: after Build was given the last tick's result and before the
// shard runs the next. A nil interest is Everything. An identity may have several sessions; each
// gets the identity's Owner rows, To events and replies.
func (b *Builder) Connect(id world.Identity, interest Interest) (SessionID, error) {
	if id == "" {
		return 0, ErrNoIdentity
	}

	if _, ok := id.Group(); ok {
		return 0, ErrGroupIdentity
	}

	if err := b.boundary(); err != nil {
		return 0, err
	}

	if interest == nil {
		interest = Everything{}
	}

	b.lastID++

	s := &session{id: b.lastID, ident: b.identityOf(id), interest: interest}
	if _, ok := interest.(Everything); ok {
		s.all = true
	} else {
		s.set.copyFrom(interest.Visible(id))

		b.sets++
	}

	if s.ident.sessions == 0 {
		b.viewers = append(b.viewers, s.ident)
		b.regroup(s.ident)
	}

	s.ident.sessions++
	b.sessions = append(b.sessions, s)
	b.byID[s.id] = s

	return s.id, nil
}

// Disconnect removes a session. It may be called at any time between two calls to Build.
func (b *Builder) Disconnect(id SessionID) error {
	s := b.byID[id]
	if s == nil {
		return ErrUnknownSession
	}

	delete(b.byID, id)

	// IDs increase with connection order, which Build must preserve.
	pos, _ := slices.BinarySearchFunc(b.sessions, id, func(other *session, want SessionID) int {
		return cmp.Compare(other.id, want)
	})
	b.sessions = slices.Delete(b.sessions, pos, pos+1)

	if !s.all {
		b.sets--
	}

	if s.ident.sessions--; s.ident.sessions == 0 {
		for _, g := range s.ident.hears {
			b.unhear(g)
		}

		b.forget(s.ident)
	}

	// With nobody connected there is nothing to keep up to date: the next Connect rereads the shard.
	if len(b.sessions) == 0 {
		b.synced = false
		// There may be no next Build to release the last private frames.
		// Keep the caller's view of the previous Build intact.
		b.frames = nil
		clear(b.touched)
		b.touched = b.touched[:0]
	}

	return nil
}

// Reply queues the outcome of a command that never reached a tick, because the transport could
// not decode it or did not admit it. It goes out in the session's next frame, to that session
// alone. Replies to commands a tick ran come from the TickResult and need no call.
func (b *Builder) Reply(id SessionID, seq uint64, code worldv2.ReplyCode, message string) error {
	s := b.byID[id]
	if s == nil {
		return ErrUnknownSession
	}

	s.queued = appendReply(s.queued, seq, uint64(code), message) //nolint:gosec // G115: an enum value

	return nil
}

// Resync makes the builder read the shard's whole state again. Call it after the state changed in
// a way no Build saw: a Load, a Restore, an edit made outside a tick, or a tick whose result was
// not built. What clients hold is then unknown, so every session must be sent a new Baseline
// before its next frame.
func (b *Builder) Resync() {
	b.resync()

	for _, p := range b.viewers {
		b.regroup(p)
	}

	for _, s := range b.sessions {
		if !s.all {
			s.set.copyFrom(s.interest.Visible(s.ident.id))
		}
	}
}

// boundary checks that a call is made between ticks. When no session was connected to keep the
// builder's picture of the shard current, it reads the shard instead.
func (b *Builder) boundary() error {
	if !b.synced {
		b.resync()
		return nil
	}

	if b.view.Tick() != b.tick {
		return ErrBuildPending
	}

	return nil
}

// resync reads from the shard everything the builder keeps between ticks: who owns each entity
// and what its root is, and the value of every row of a SyncEvery table, which becomes the value
// clients are taken to hold.
func (b *Builder) resync() {
	b.tick = b.view.Tick()

	clear(b.ents)
	b.ents = b.ents[:0]

	for i := range b.view.EntitySlots() {
		if slot := b.view.EntitySlot(i); slot.Alive {
			b.track(entityOf(uint32(i), slot.Generation))
		}
	}

	var scratch []byte

	for _, t := range b.tables {
		if t.sync == nil {
			continue
		}

		t.sync.clear()

		for i := range t.view.Len() {
			e, ptr := t.view.Row(i)
			scratch = t.codec.Append(scratch[:0], ptr)
			t.sync.sent(e, scratch)
		}
	}

	b.synced = true
}

func (b *Builder) identityOf(id world.Identity) *identity {
	if known := b.idents[id]; known != nil {
		return known
	}

	_, group := id.Group()
	created := &identity{id: id, group: group}
	b.idents[id] = created

	return created
}

// track records the root and owner, which stay the same for the entity's
// lifetime. Resolve the owner's connection only when routing an Owner row.
func (b *Builder) track(e world.Entity) {
	idx := int(e.Index())
	if idx >= len(b.ents) {
		b.ents = slices.Grow(b.ents, idx+1-len(b.ents))[:idx+1]
	}

	slot := b.view.EntitySlot(idx)
	root := e

	for parent := slot.Parent; !parent.IsZero(); parent = b.view.EntitySlot(int(parent.Index())).Parent {
		root = parent
	}

	b.ents[idx] = entityInfo{gen: e.Generation(), root: root, owner: slot.Owner}
}

func (b *Builder) spawned(entities []world.Entity) {
	for _, e := range entities {
		b.track(e)
	}
}

func (b *Builder) destroyed(entities []world.Entity) {
	for _, e := range entities {
		if info := b.info(e); info != nil {
			*info = entityInfo{}
		}
	}
}

// info returns what the builder knows of e, or nil when e is not an entity it has seen alive.
func (b *Builder) info(e world.Entity) *entityInfo {
	idx := int(e.Index())
	if idx >= len(b.ents) || b.ents[idx].gen != e.Generation() || e.IsZero() {
		return nil
	}

	return &b.ents[idx]
}

// ownerOf resolves the owner lazily, so login and logout need no walks of
// the entity table. Entities never change owner during their lifetime.
func (b *Builder) ownerOf(e world.Entity) *identity {
	info := b.info(e)
	if info == nil {
		return nil
	}

	if info.link != nil && info.link.online != nil {
		return info.link.online
	}

	id := b.idents[info.owner]
	if id != nil {
		if id.link == nil {
			id.link = &connection{online: id}
		}

		info.link = id.link
	}

	return id
}
