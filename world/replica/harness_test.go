package replica_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/replica"
	"github.com/argus-labs/world-engine/world/replica/replicatest"
)

// client is one session with the mirror that applies its messages.
type client struct {
	id       replica.SessionID
	identity world.Identity
	mirror   *replica.Mirror
	// interest is nil for a client that sees the whole shard.
	interest *hashInterest
	// before is the set the client's interest held when the tick in hand started.
	before replica.EntitySet
	// heard is the groups the client's identity heard when the tick in hand started.
	heard []world.Identity
}

// connect opens a session, applies its baseline to a new mirror and returns the client.
func (w *testWorld) connect(identity world.Identity, interest *hashInterest) *client {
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
func (w *testWorld) baseline(c *client) {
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
func (w *testWorld) deliver(frames []replica.Frame, clients ...*client) {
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
func (w *testWorld) visible(c *client) replicatest.State {
	set := replica.AllEntities()
	if c.interest != nil {
		set = c.interest.compute()
	}

	return replicatest.Visible(w.shard, w.catalog, c.identity, set, w.heard(c.identity)...)
}

// heard returns, in storage of its own, what the test world's membership says identity hears now.
// It may hold identities that are not groups, which the reference ignores.
func (w *testWorld) heard(identity world.Identity) []world.Identity {
	if w.membership == nil {
		return nil
	}

	return slices.Clone(w.membership.Groups(identity))
}

// groups are the groups a hashMembership puts players in. g:none, which owns entities too, is
// never heard.
var groups = []world.Identity{red, blue}

// hashMembership puts each player in each group by a hash of the player, the group and a phase
// that moves every few ticks: players join and leave groups all the time. Its answers also carry
// what the builder must ignore: repeats, the viewer itself, another player and the empty identity.
// It hands out the same storage on every call, as the Membership contract allows.
type hashMembership struct {
	shard *world.World
	salt  uint64
	out   []world.Identity
}

func (m *hashMembership) Groups(viewer world.Identity) []world.Identity {
	phase := uint64(m.shard.View().Tick()) / 3
	who := uint64(slices.Index(players, viewer))

	m.out = m.out[:0]

	for i, g := range groups {
		if mix(m.salt, who, uint64(i), phase)%2 == 0 {
			m.out = append(m.out, g, g)
		}
	}

	m.out = append(m.out, viewer, "p:z", "")

	return m.out
}

// newHashGroupWorld returns a test world whose players hear groups by a hashMembership.
func newHashGroupWorld(t testing.TB, salt uint64, opts ...replica.Option) *testWorld {
	t.Helper()

	m := &hashMembership{salt: salt}
	w := newWorld(t, append(opts, replica.WithMembership(m))...)
	m.shard, w.membership = w.shard, m

	return w
}

// requireExact fails unless the client's mirror holds exactly what it is entitled to see, every
// table included.
func (w *testWorld) requireExact(c *client) {
	w.t.Helper()

	diff := replicatest.Diff(w.catalog, w.visible(c), replicatest.Held(c.mirror, w.catalog))
	require.Empty(w.t, diff, "client %s at tick %d", c.identity, w.shard.TickNum())
}

// alive returns the live entities in index order.
func (w *testWorld) alive() []world.Entity {
	view := w.shard.View()

	var out []world.Entity

	for i := range view.EntitySlots() {
		if slot := view.EntitySlot(i); slot.Alive {
			out = append(out, world.Entity(uint64(i)<<32|uint64(slot.Generation)))
		}
	}

	return out
}

// roots maps every live entity to the root of its parent chain.
func (w *testWorld) roots() map[world.Entity]world.Entity {
	view := w.shard.View()
	out := map[world.Entity]world.Entity{}

	for _, e := range w.alive() {
		out[e] = replicatest.Root(view, e)
	}

	return out
}

// hashInterest is an interest that holds about two roots in three, chosen by a hash of the
// entity and of a phase that moves every few ticks: entities enter and leave it all the time. It
// hands out the same storage on every call, as the Interest contract allows.
type hashInterest struct {
	shard *world.World
	salt  uint64
	set   replica.EntitySet
}

func (h *hashInterest) Visible(world.Identity) replica.EntitySet {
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

		e := world.Entity(uint64(i)<<32 | uint64(slot.Generation))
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
func wantReplies(result world.TickResult, identity world.Identity) []replica.Reply {
	codes := map[world.ReplyCode]worldv2.ReplyCode{
		world.CodeOK:        worldv2.ReplyCode_REPLY_CODE_OK,
		world.CodeRejected:  worldv2.ReplyCode_REPLY_CODE_REJECTED,
		world.CodeInternal:  worldv2.ReplyCode_REPLY_CODE_INTERNAL,
		world.CodeUnhandled: worldv2.ReplyCode_REPLY_CODE_UNHANDLED,
		world.CodeForbidden: worldv2.ReplyCode_REPLY_CODE_FORBIDDEN,
		world.CodeUnknown:   worldv2.ReplyCode_REPLY_CODE_UNKNOWN,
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
// entity in neither was never seen alive at a tick boundary. heard is the groups the client hears
// after the tick: an event To a group reaches its hearers as of the end of the tick.
func expectEvents(
	result world.TickResult,
	c *client,
	after *replica.EntitySet,
	rootsBefore, rootsAfter map[world.Entity]world.Entity,
	heard []world.Identity,
) wantEvents {
	var want wantEvents

	want.shouts = slices.Clone(world.EventsOf[Shout](result.Changes))

	for _, ev := range world.EventsOf[Seen](result.Changes) {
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

	for _, ev := range world.EventsOf[Whisper](result.Changes) {
		if replicatest.Hears(c.identity, heard, world.Identity(ev.To)) {
			want.whispers = append(want.whispers, ev)
		}
	}

	for _, ev := range world.EventsOf[Note](result.Changes) {
		if replicatest.Hears(c.identity, heard, world.Identity(ev.To)) {
			want.notes = append(want.notes, ev)
		}
	}

	byRecipient(want.whispers, func(e Whisper) string { return e.To })
	byRecipient(want.notes, func(e Note) string { return e.To })

	return want
}

func gotEvents(m *replica.Mirror) wantEvents {
	return wantEvents{
		shouts:   replica.EventsOf[Shout](m),
		seen:     replica.EventsOf[Seen](m),
		whispers: byRecipient(replica.EventsOf[Whisper](m), func(e Whisper) string { return e.To }),
		notes:    byRecipient(replica.EventsOf[Note](m), func(e Note) string { return e.To }),
	}
}

// byRecipient orders To events by the identity they are addressed to, keeping the order of each
// identity's own. A client's player and each group it hears send a batch apiece, and the order
// across batches is not meaningful.
func byRecipient[E any](events []E, to func(E) string) []E {
	slices.SortStableFunc(events, func(a, b E) int { return strings.Compare(to(a), to(b)) })
	return events
}

// syncHistory remembers, for every row of the SyncEvery tables, each value the row has held since
// it was inserted: the values a client may hold between flushes.
type syncHistory struct {
	w      *testWorld
	every  map[uint32]uint64
	values map[replicatest.Key]map[string]struct{}
}

func newSyncHistory(w *testWorld) *syncHistory {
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
