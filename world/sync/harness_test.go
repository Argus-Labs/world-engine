package sync_test

import (
	"reflect"
	"slices"

	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/sync/synctest"
)

// client is one session with the mirror that applies its messages.
type client struct {
	id       sync.SessionID
	identity world.Identity
	mirror   *sync.Mirror
	// interest is nil for a client that sees the whole shard.
	interest *hashInterest
	// before is the set the client's interest held when the tick in hand started.
	before sync.EntitySet
}

// connect opens a session, applies its baseline to a new mirror and returns the client.
func (w *testWorld) connect(identity world.Identity, interest *hashInterest) *client {
	w.t.Helper()

	c := &client{
		identity: identity, mirror: sync.NewMirror(w.catalog), interest: interest,
		before: sync.AllEntities(),
	}

	var err error
	if interest == nil {
		c.id, err = w.builder.Connect(identity, sync.Everything{})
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
func (w *testWorld) deliver(frames []sync.Frame, clients ...*client) {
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
func (w *testWorld) visible(c *client) synctest.State {
	set := sync.AllEntities()
	if c.interest != nil {
		set = c.interest.compute()
	}

	return synctest.Visible(w.shard, w.catalog, c.identity, set)
}

// requireExact fails unless the client's mirror holds exactly what it is entitled to see, every
// table included.
func (w *testWorld) requireExact(c *client) {
	w.t.Helper()

	diff := synctest.Diff(w.catalog, w.visible(c), synctest.Held(c.mirror, w.catalog))
	require.Empty(w.t, diff, "client %s at tick %d", c.identity, w.shard.TickNum())
}

// alive returns the live entities in index order.
func (w *testWorld) alive() []world.Entity {
	view := w.shard.View()

	var out []world.Entity

	for i := range view.EntitySlots() {
		if slot := view.EntitySlot(i); slot.Alive {
			out = append(out, world.EntityFromSlot(uint32(i), slot.Generation))
		}
	}

	return out
}

// roots maps every live entity to the root of its parent chain.
func (w *testWorld) roots() map[world.Entity]world.Entity {
	view := w.shard.View()
	out := map[world.Entity]world.Entity{}

	for _, e := range w.alive() {
		out[e] = synctest.Root(view, e)
	}

	return out
}

// hashInterest is an interest that holds about two roots in three, chosen by a hash of the
// entity and of a phase that moves every few ticks: entities enter and leave it all the time. It
// hands out the same storage on every call, as the Interest contract allows.
type hashInterest struct {
	shard *world.World
	salt  uint64
	set   sync.EntitySet
}

func (h *hashInterest) Visible(world.Identity) sync.EntitySet {
	h.set.Clear()
	h.fill(&h.set)

	return h.set
}

// compute returns the set in storage of its own.
func (h *hashInterest) compute() sync.EntitySet {
	var set sync.EntitySet

	h.fill(&set)

	return set
}

func (h *hashInterest) fill(set *sync.EntitySet) {
	view := h.shard.View()
	phase := uint64(view.Tick()) / 3

	for i := range view.EntitySlots() {
		slot := view.EntitySlot(i)
		if !slot.Alive || !slot.Parent.IsZero() {
			continue
		}

		e := world.EntityFromSlot(uint32(i), slot.Generation)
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
func wantReplies(result world.TickResult, identity world.Identity) []sync.Reply {
	codes := map[world.ReplyCode]worldv3.ReplyCode{
		world.CodeOK:        worldv3.ReplyCode_REPLY_CODE_OK,
		world.CodeRejected:  worldv3.ReplyCode_REPLY_CODE_REJECTED,
		world.CodeInternal:  worldv3.ReplyCode_REPLY_CODE_INTERNAL,
		world.CodeUnhandled: worldv3.ReplyCode_REPLY_CODE_UNHANDLED,
		world.CodeForbidden: worldv3.ReplyCode_REPLY_CODE_FORBIDDEN,
		world.CodeUnknown:   worldv3.ReplyCode_REPLY_CODE_UNKNOWN,
	}

	var out []sync.Reply

	for _, r := range result.Replies {
		if r.Sender == identity {
			out = append(out, sync.Reply{Seq: r.Seq, Code: codes[r.Code], Message: r.Message})
		}
	}

	return out
}

// expectEvents works out, from the tick's ChangeSet alone, the exact ordered sequence of events a
// client must receive. rootsBefore and rootsAfter map the entities alive before and after the tick
// to their roots; an entity in neither was never seen alive at a tick boundary.
func expectEvents(
	w *testWorld,
	result world.TickResult,
	c *client,
	after *sync.EntitySet,
	rootsBefore, rootsAfter map[world.Entity]world.Entity,
) []any {
	w.t.Helper()

	var want []any

	for i := range result.Changes.Events {
		ev := &result.Changes.Events[i]

		switch ev.Audience {
		case world.AudienceBroadcast:
			want = append(want, decodeEventValue(w, ev))
		case world.AudienceIdentity:
			if ev.Target == c.identity {
				want = append(want, decodeEventValue(w, ev))
			}
		case world.AudienceEntity:
			if c.interest == nil {
				want = append(want, decodeEventValue(w, ev))
				continue
			}

			root, known := rootsAfter[ev.Entity]
			if !known {
				root, known = rootsBefore[ev.Entity]
			}

			if known && (c.before.Has(root) || after.Has(root)) {
				want = append(want, decodeEventValue(w, ev))
			}
		}
	}

	return want
}

func decodeEventValue(w *testWorld, ev *world.EmittedEvent) any {
	w.t.Helper()

	entry, ok := w.catalog.ByType(ev.Entry.Type)
	require.True(w.t, ok)

	ptr := reflect.New(entry.Type)
	require.NoError(w.t, entry.Codec.Decode(ev.Payload, ptr.UnsafePointer()))

	return ptr.Elem().Interface()
}

func gotEvents(m *sync.Mirror) []any {
	raw := m.Events()
	if len(raw) == 0 {
		return nil
	}

	out := make([]any, len(raw))
	for i, ev := range raw {
		out[i] = ev.Value()
	}

	return out
}
