package replica_test

import (
	"maps"
	"slices"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica/replicatest"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// client is one session with the mirror that applies its messages.
type client struct {
	id       replica.SessionID
	identity cardinal.Identity
	mirror   *replica.Mirror
	// interest is nil for a client that sees the whole shard.
	interest *hashInterest
	// before is the set the client's interest held when the tick in hand started.
	before replica.EntitySet
}

// connect opens a session, applies its baseline to a new mirror and returns the client.
func (w *world) connect(identity cardinal.Identity, interest *hashInterest) *client {
	w.t.Helper()

	c := &client{
		identity: identity, mirror: replica.NewMirror(w.catalog), interest: interest,
		before: replica.AllEntities(),
	}

	var err error
	if interest == nil {
		c.id, err = w.builder.Connect(identity, replica.Everything{})
	} else {
		c.id, err = w.builder.Connect(identity, interest)
		c.before = interest.compute()
	}

	require.NoError(w.t, err)
	w.baseline(c)

	return c
}

// baseline sends the client a baseline of the current tick.
func (w *world) baseline(c *client) {
	w.t.Helper()

	parts, err := w.builder.Baseline(c.id)
	require.NoError(w.t, err)
	require.NotEmpty(w.t, parts)

	for i, part := range parts {
		require.NoError(w.t, c.mirror.Apply(part))
		require.Equal(w.t, i == len(parts)-1, c.mirror.Ready(), "a mirror is ready after the last part only")
	}

	require.Equal(w.t, w.shard.TickNum(), c.mirror.Tick())
}

// deliver applies each frame to the mirror of the client it is for. Every client must get one.
func (w *world) deliver(frames []replica.Frame, clients ...*client) {
	w.t.Helper()

	require.Len(w.t, frames, len(clients))

	for _, frame := range frames {
		i := slices.IndexFunc(clients, func(c *client) bool { return c.id == frame.Session })
		require.GreaterOrEqual(w.t, i, 0, "a frame for a session that is not connected")

		msg := frame.AppendTo(nil)
		require.Len(w.t, msg, frame.Len())
		require.NoError(w.t, clients[i].mirror.Apply(msg))
		require.Equal(w.t, w.shard.TickNum(), clients[i].mirror.Tick())
		require.Zero(w.t, clients[i].mirror.Gaps(), "the builder sends a frame every tick")
	}
}

// visible returns what the client is entitled to see now.
func (w *world) visible(c *client) replicatest.State {
	set := replica.AllEntities()
	if c.interest != nil {
		set = c.interest.compute()
	}

	return replicatest.Visible(w.shard, w.catalog, c.identity, set)
}

// requireExact fails unless the client's mirror holds exactly what it is entitled to see, every
// table included.
func (w *world) requireExact(c *client) {
	w.t.Helper()

	diff := replicatest.Diff(w.catalog, w.visible(c), replicatest.Held(c.mirror, w.catalog))
	require.Empty(w.t, diff, "client %s at tick %d", c.identity, w.shard.TickNum())
}

// alive returns the live entities in index order.
func (w *world) alive() []cardinal.Entity {
	view := w.shard.View()

	var out []cardinal.Entity

	for i := range view.EntitySlots() {
		if slot := view.EntitySlot(i); slot.Alive {
			out = append(out, cardinal.Entity(uint64(i)<<32|uint64(slot.Generation)))
		}
	}

	return out
}

// roots maps every live entity to the root of its parent chain.
func (w *world) roots() map[cardinal.Entity]cardinal.Entity {
	view := w.shard.View()
	out := map[cardinal.Entity]cardinal.Entity{}

	for _, e := range w.alive() {
		out[e] = replicatest.Root(view, e)
	}

	return out
}

// hashInterest is an interest that holds about two roots in three, chosen by a hash of the
// entity and of a phase that moves every few ticks: entities enter and leave it all the time. It
// hands out the same storage on every call, as the Interest contract allows.
type hashInterest struct {
	shard *cardinal.Shard
	salt  uint64
	set   replica.EntitySet
}

func (h *hashInterest) Visible(cardinal.Identity) replica.EntitySet {
	h.set.Clear()
	h.fill(&h.set)

	return h.set
}

// compute returns the set in storage of its own.
func (h *hashInterest) compute() replica.EntitySet {
	var set replica.EntitySet

	h.fill(&set)

	return set
}

func (h *hashInterest) fill(set *replica.EntitySet) {
	view := h.shard.View()
	phase := uint64(view.Tick()) / 3

	for i := range view.EntitySlots() {
		slot := view.EntitySlot(i)
		if !slot.Alive || !slot.Parent.IsZero() {
			continue
		}

		e := cardinal.Entity(uint64(i)<<32 | uint64(slot.Generation))
		if mix(h.salt, uint64(e), phase)%3 != 0 {
			set.Add(e)
		}
	}
}

func mix(vals ...uint64) uint64 {
	h := uint64(0x9e3779b97f4a7c15)
	for _, v := range vals {
		h ^= v
		h *= 0xbf58476d1ce4e5b9
		h ^= h >> 31
	}

	return h
}

// wantReplies returns the replies a tick result holds for one identity, as a frame carries them.
func wantReplies(result cardinal.TickResult, identity cardinal.Identity) []replica.Reply {
	codes := map[cardinal.ReplyCode]cardinalv2.ReplyCode{
		cardinal.CodeOK:        cardinalv2.ReplyCode_REPLY_CODE_OK,
		cardinal.CodeRejected:  cardinalv2.ReplyCode_REPLY_CODE_REJECTED,
		cardinal.CodeInternal:  cardinalv2.ReplyCode_REPLY_CODE_INTERNAL,
		cardinal.CodeUnhandled: cardinalv2.ReplyCode_REPLY_CODE_UNHANDLED,
		cardinal.CodeForbidden: cardinalv2.ReplyCode_REPLY_CODE_FORBIDDEN,
		cardinal.CodeUnknown:   cardinalv2.ReplyCode_REPLY_CODE_UNKNOWN,
	}

	var out []replica.Reply

	for _, r := range result.Replies {
		if r.Sender == identity {
			out = append(out, replica.Reply{Seq: r.Seq, Code: codes[r.Code], Message: r.Message})
		}
	}

	return out
}

// wantEvents is the events of one tick a client is entitled to, by type.
type wantEvents struct {
	shouts   []Shout
	seen     []Seen
	whispers []Whisper
	notes    []Note
}

// expectEvents works out, from the tick's ChangeSet alone, the events a client must receive.
// rootsBefore and rootsAfter map the entities alive before and after the tick to their roots; an
// entity in neither was never seen alive at a tick boundary.
func expectEvents(
	result cardinal.TickResult,
	c *client,
	after *replica.EntitySet,
	rootsBefore, rootsAfter map[cardinal.Entity]cardinal.Entity,
) wantEvents {
	var want wantEvents

	want.shouts = slices.Clone(cardinal.EventsOf[Shout](result.Changes))

	for _, ev := range cardinal.EventsOf[Seen](result.Changes) {
		if c.interest == nil {
			want.seen = append(want.seen, ev)
			continue
		}

		root, known := rootsAfter[ev.Entity]
		if !known {
			root, known = rootsBefore[ev.Entity]
		}

		if known && (c.before.Has(root) || after.Has(root)) {
			want.seen = append(want.seen, ev)
		}
	}

	for _, ev := range cardinal.EventsOf[Whisper](result.Changes) {
		if cardinal.Identity(ev.To) == c.identity {
			want.whispers = append(want.whispers, ev)
		}
	}

	for _, ev := range cardinal.EventsOf[Note](result.Changes) {
		if cardinal.Identity(ev.To) == c.identity {
			want.notes = append(want.notes, ev)
		}
	}

	return want
}

func gotEvents(m *replica.Mirror) wantEvents {
	return wantEvents{
		shouts:   replica.EventsOf[Shout](m),
		seen:     replica.EventsOf[Seen](m),
		whispers: replica.EventsOf[Whisper](m),
		notes:    replica.EventsOf[Note](m),
	}
}

// syncHistory remembers, for every row of the SyncEvery tables, each value the row has held since
// it was inserted: the values a client may hold between flushes.
type syncHistory struct {
	w      *world
	every  map[uint32]uint64
	values map[replicatest.Key]map[string]struct{}
}

func newSyncHistory(w *world) *syncHistory {
	h := &syncHistory{
		w:      w,
		every:  map[uint32]uint64{typeID[Slow](w): slowEvery, typeID[OwnSlow](w): ownSlowEvery},
		values: map[replicatest.Key]map[string]struct{}{},
	}
	h.record()

	return h
}

// record notes the committed value of every SyncEvery row and forgets the rows that are gone.
func (h *syncHistory) record() {
	view := h.w.shard.View()
	seen := map[replicatest.Key]struct{}{}

	for i := range view.Tables() {
		table := view.Table(i)

		entry, _ := h.w.catalog.ByType(table.Entry().Type)
		if _, slow := h.every[entry.ID]; !slow {
			continue
		}

		for j := range table.Len() {
			e, ptr := table.Row(j)
			key := replicatest.Key{Type: entry.ID, Entity: e}
			seen[key] = struct{}{}

			if h.values[key] == nil {
				h.values[key] = map[string]struct{}{}
			}

			h.values[key][string(entry.Codec.Append(nil, ptr))] = struct{}{}
		}
	}

	maps.DeleteFunc(h.values, func(key replicatest.Key, _ map[string]struct{}) bool {
		_, ok := seen[key]
		return !ok
	})
}

// check holds a client's mirror to the mirror property after a tick. Every-tick tables and
// singletons must equal the visible state. A SyncEvery table must hold exactly the visible rows;
// each row equals the visible value on a flush tick and when it is in urgent, and otherwise is
// one of the values the server has had for it.
func (h *syncHistory) check(c *client, urgent map[replicatest.Key]struct{}) {
	h.w.t.Helper()

	want, got := h.w.visible(c), replicatest.Held(c.mirror, h.w.catalog)
	tick := uint64(h.w.shard.TickNum())

	for key, held := range got.Rows {
		every, slow := h.every[key.Type]
		if !slow {
			continue
		}

		if _, ok := want.Rows[key]; !ok {
			continue // Diff reports it.
		}

		_, isUrgent := urgent[key]
		if tick%every == 0 || isUrgent {
			continue // Diff holds it to the visible value.
		}

		_, had := h.values[key][string(held)]
		require.True(h.w.t, had, "client %s at tick %d: row %v holds %x, a value the server never had",
			c.identity, tick, key, held)

		// Between flushes the mirror may lag: compare it with itself.
		want.Rows[key] = held
	}

	require.Empty(h.w.t, replicatest.Diff(h.w.catalog, want, got), "client %s at tick %d", c.identity, tick)
}
