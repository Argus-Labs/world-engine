package sync_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/sync/synctest"
	"github.com/argus-labs/world-engine/world/wire"
)

// encode returns the wire encoding of a registered value.
func encode[T any](w *testWorld, v T) []byte {
	w.t.Helper()

	codec, err := wire.CodecFor[T](w.catalog)
	require.NoError(w.t, err)

	return codec.Append(nil, &v)
}

func marshal(t *testing.T, msg proto.Message) []byte {
	t.Helper()

	b, err := proto.Marshal(msg)
	require.NoError(t, err)

	return b
}

func baselineMsg(baseline *worldv3.Baseline) *worldv3.ServerMessage {
	return &worldv3.ServerMessage{Kind: &worldv3.ServerMessage_Baseline{Baseline: baseline}}
}

func frameMsg(frame *worldv3.TickFrame) *worldv3.ServerMessage {
	return &worldv3.ServerMessage{Kind: &worldv3.ServerMessage_Tick{Tick: frame}}
}

func pubRows(w *testWorld, rows map[world.Entity]Pub) *worldv3.TableUpserts {
	up := &worldv3.TableUpserts{TypeId: typeID[Pub](w)}

	keys := make([]world.Entity, 0, len(rows))
	for e := range rows {
		keys = append(keys, e)
	}

	slices.Sort(keys)

	for _, e := range keys {
		up.Indexes = append(up.Indexes, e.Index())
		up.Generations = append(up.Generations, e.Generation())
		up.Rows = append(up.Rows, encode(w, rows[e]))
	}

	return up
}

func pubDeletes(w *testWorld, entities ...world.Entity) *worldv3.TableDeletes {
	del := &worldv3.TableDeletes{TypeId: typeID[Pub](w)}
	for _, e := range entities {
		del.Indexes = append(del.Indexes, e.Index())
		del.Generations = append(del.Generations, e.Generation())
	}

	return del
}

// readyMirror returns a mirror that holds an empty baseline of tick 10.
func readyMirror(t *testing.T, w *testWorld) *sync.Mirror {
	t.Helper()

	m := sync.NewMirror(w.catalog)
	require.NoError(t, m.Apply(marshal(t, baselineMsg(&worldv3.Baseline{Tick: 10}))))
	require.True(t, m.Ready())

	return m
}

const (
	e1 = world.Entity(1<<32 | 1)
	e2 = world.Entity(2<<32 | 1)
	e3 = world.Entity(3<<32 | 7)
)

func TestMirrorAppliesSectionsInFieldOrder(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	// One frame's sections, each encoded on its own: a TickFrame may arrive with them in any
	// order, and split, which is how the builder sends a session its shared and its own part.
	tick := marshal(t, &worldv3.TickFrame{Tick: 11})
	upserts := marshal(t, &worldv3.TickFrame{Upserts: []*worldv3.TableUpserts{
		pubRows(w, map[world.Entity]Pub{e1: {N: 1}, e2: {N: 2}}),
	}})
	single := marshal(t, &worldv3.TickFrame{Singletons: []*worldv3.SingletonUpsert{
		{TypeId: typeID[Score](w), Value: encode(w, Score{N: 3})},
	}})
	events := marshal(t, &worldv3.TickFrame{Events: []*worldv3.Event{
		{TypeId: typeID[Seen](w), Payload: encode(w, Seen{Entity: e1, N: 4})},
	}})
	deletes := marshal(t, &worldv3.TickFrame{Deletes: []*worldv3.TableDeletes{pubDeletes(w, e1)}})
	replies := marshal(t, &worldv3.TickFrame{
		Replies: []*worldv3.Reply{{Seq: 5, Code: worldv3.ReplyCode_REPLY_CODE_OK}},
	})

	orders := map[string][][]byte{
		"field order": {tick, upserts, single, events, deletes, replies},
		"reversed":    {replies, deletes, events, single, upserts, tick},
		"interleaved": {deletes, tick, replies, upserts, events, single},
	}

	for name, order := range orders {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			m := readyMirror(t, w)

			var scoreAtEvent, rowAtEvent []any

			m.OnEvent(func(sync.Event) {
				score, _ := sync.GetVar[Score](m)
				scoreAtEvent = append(scoreAtEvent, score)
				rowAtEvent = append(rowAtEvent, sync.Has[Pub](m, e1))
			})

			// ServerMessage.tick is field 3, length-delimited.
			body := slices.Concat(order...)
			msg := protowire.AppendBytes(protowire.AppendTag(nil, 3, protowire.BytesType), body)
			require.NoError(t, m.Apply(msg))

			// The delete of e1 is applied after its upsert, wherever it stood on the wire; the
			// event saw the upserted row and the new var.
			assert.False(t, sync.Has[Pub](m, e1))
			assert.Equal(t, []any{Score{N: 3}}, scoreAtEvent)
			assert.Equal(t, []any{true}, rowAtEvent)

			row, ok := sync.Get[Pub](m, e2)
			require.True(t, ok)
			assert.Equal(t, Pub{N: 2}, row)
			assert.Equal(t, world.TickNum(11), m.Tick())
			assert.Len(t, m.Replies(), 1)
		})
	}
}

func TestMirrorPreservesOrderedEventsAcrossTypes(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := readyMirror(t, w)

	var seen []any

	m.OnEvent(func(ev sync.Event) {
		seen = append(seen, ev.Value())
	})

	require.NoError(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{
		Tick: 11,
		Events: []*worldv3.Event{
			{TypeId: typeID[Shout](w), Payload: encode(w, Shout{N: 1})},
			{TypeId: typeID[Seen](w), Payload: encode(w, Seen{Entity: e1, N: 2})},
			{TypeId: typeID[Shout](w), Payload: encode(w, Shout{N: 3})},
			{TypeId: typeID[Whisper](w), Payload: encode(w, Whisper{To: string(alice), N: 4})},
			{TypeId: typeID[Shout](w), Payload: nil},
		},
	}))))

	want := []any{
		Shout{N: 1},
		Seen{Entity: e1, N: 2},
		Shout{N: 3},
		Whisper{To: string(alice), N: 4},
		Shout{N: 0},
	}
	assert.Equal(t, want, seen)
	assert.Equal(t, want, gotEvents(m))
}

func TestMirrorTypedReads(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := sync.NewMirror(w.catalog)

	require.NoError(t, m.Apply(marshal(t, baselineMsg(&worldv3.Baseline{
		Tick:   4,
		Tables: []*worldv3.TableUpserts{pubRows(w, map[world.Entity]Pub{e1: {N: 1}, e2: {N: 2}, e3: {N: 3}})},
	}))))

	assert.Equal(t, 3, sync.Len[Pub](m))
	assert.Zero(t, sync.Len[Own](m))
	assert.Zero(t, sync.Len[Shout](m), "an event type is not a table")
	assert.True(t, sync.Has[Pub](m, e3))
	assert.False(t, sync.Has[Pub](m, world.Entity(3<<32|6)), "another generation is another entity")

	_, ok := sync.Get[Shout](m, e1)
	assert.False(t, ok)

	_, ok = sync.GetVar[Pub](m)
	assert.False(t, ok, "a table is not a var")

	score, ok := sync.GetVar[Score](m)
	assert.True(t, ok)
	assert.Equal(t, Score{}, score, "a var nothing has set is zero")

	got := maps.Collect(sync.All[Pub](m))

	assert.Equal(t, map[world.Entity]Pub{e1: {N: 1}, e2: {N: 2}, e3: {N: 3}}, got)

	for range sync.All[Pub](m) {
		break // stopping early is fine
	}

	for range sync.All[Shout](m) {
		t.Fatal("an event type has no rows")
	}

	// A delete fills the hole with the last row; the rest stay readable.
	require.NoError(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{
		Tick:    5,
		Deletes: []*worldv3.TableDeletes{pubDeletes(w, e1, world.Entity(9<<32|1))},
	}))))
	assert.Equal(t, 2, sync.Len[Pub](m))

	row, ok := sync.Get[Pub](m, e3)
	require.True(t, ok)
	assert.Equal(t, Pub{N: 3}, row)
}

func TestMirrorRefusesMalformedFramesWhole(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	good := pubRows(w, map[world.Entity]Pub{e1: {N: 1}})

	short := pubRows(w, map[world.Entity]Pub{e1: {N: 1}, e2: {N: 2}})
	short.Rows = short.GetRows()[:1]

	noGen := pubRows(w, map[world.Entity]Pub{e1: {N: 1}})
	noGen.Generations = nil

	zero := pubRows(w, map[world.Entity]Pub{e1: {N: 1}})
	zero.Generations[0] = 0

	garbage := pubRows(w, map[world.Entity]Pub{e1: {N: 1}})
	garbage.Rows[0] = []byte{0xff, 0xff, 0xff}

	wrongKind := pubRows(w, map[world.Entity]Pub{e1: {N: 1}})
	wrongKind.TypeId = typeID[Shout](w)

	rows := []*worldv3.TableUpserts{good}

	cases := map[string]*worldv3.TickFrame{
		"fewer rows than keys":       {Tick: 11, Upserts: []*worldv3.TableUpserts{good, short}},
		"no generations":             {Tick: 11, Upserts: []*worldv3.TableUpserts{good, noGen}},
		"entity zero":                {Tick: 11, Upserts: []*worldv3.TableUpserts{good, zero}},
		"a row that does not decode": {Tick: 11, Upserts: []*worldv3.TableUpserts{good, garbage}},
		"an event type as a table":   {Tick: 11, Upserts: []*worldv3.TableUpserts{good, wrongKind}},
		"a var that does not decode": {Tick: 11, Upserts: rows, Singletons: []*worldv3.SingletonUpsert{
			{TypeId: typeID[Score](w), Value: []byte{0xff}},
		}},
		"a table as a var": {Tick: 11, Upserts: rows, Singletons: []*worldv3.SingletonUpsert{
			{TypeId: typeID[Pub](w)},
		}},
		"an event that does not decode": {Tick: 11, Upserts: rows, Events: []*worldv3.Event{
			{TypeId: typeID[Shout](w), Payload: []byte{0xff}},
		}},
		"a table as an event": {Tick: 11, Upserts: rows, Events: []*worldv3.Event{
			{TypeId: typeID[Pub](w), Payload: nil},
		}},
		"deletes of different lengths": {Tick: 11, Upserts: rows, Deletes: []*worldv3.TableDeletes{
			{TypeId: typeID[Pub](w), Indexes: []uint32{1, 2}, Generations: []uint32{1}},
		}},
		"an event type as a table delete": {Tick: 11, Upserts: rows, Deletes: []*worldv3.TableDeletes{
			{TypeId: typeID[Shout](w), Indexes: []uint32{1}, Generations: []uint32{1}},
		}},
		"a var as a table delete": {Tick: 11, Upserts: rows, Deletes: []*worldv3.TableDeletes{
			{TypeId: typeID[Score](w), Indexes: []uint32{1}, Generations: []uint32{1}},
		}},
	}

	for name, frame := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			m := readyMirror(t, w)
			before := synctest.Held(m, w.catalog)

			require.ErrorIs(t, m.Apply(marshal(t, frameMsg(frame))), sync.ErrMalformed)

			// Nothing of the frame was applied, not even the table that was well formed.
			assert.Empty(t, synctest.Diff(w.catalog, before, synctest.Held(m, w.catalog)))
			assert.Equal(t, world.TickNum(10), m.Tick())
		})
	}

	m := readyMirror(t, w)
	require.ErrorIs(t, m.Apply([]byte{0x1a, 0x05, 0x01}), sync.ErrMalformed, "bytes that are not a message")

	// The same checks hold for a baseline.
	require.ErrorIs(t,
		m.Apply(marshal(t, baselineMsg(&worldv3.Baseline{Tick: 12, Tables: []*worldv3.TableUpserts{short}}))),
		sync.ErrMalformed)
	require.ErrorIs(t,
		m.Apply(marshal(t, baselineMsg(&worldv3.Baseline{Tick: 12, Singletons: []*worldv3.SingletonUpsert{
			{TypeId: typeID[Score](w), Value: []byte{0xff}},
		}}))),
		sync.ErrMalformed)
	assert.True(t, m.Ready())
	assert.Equal(t, world.TickNum(10), m.Tick())
}

func TestMirrorSkipsWhatItDoesNotKnow(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := readyMirror(t, w)

	const unknown = 9999

	require.NoError(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{
		Tick: 11,
		Upserts: []*worldv3.TableUpserts{
			{TypeId: unknown, Indexes: []uint32{1}, Generations: []uint32{1}, Rows: [][]byte{{0xff}}},
			pubRows(w, map[world.Entity]Pub{e1: {N: 1}}),
		},
		Singletons: []*worldv3.SingletonUpsert{{TypeId: unknown, Value: []byte{0xff}}},
		Events:     []*worldv3.Event{{TypeId: unknown, Payload: []byte{0xff}}},
		Deletes:    []*worldv3.TableDeletes{{TypeId: unknown, Indexes: []uint32{1}, Generations: []uint32{1}}},
		Replies:    []*worldv3.Reply{{Seq: 1, Code: 77}},
	}))))

	assert.True(t, sync.Has[Pub](m, e1))
	assert.Empty(t, m.Events())
	require.Len(t, m.Replies(), 1)
	assert.False(t, m.Replies()[0].OK(), "a reply code the client does not know is a failure")

	// A message of a kind this build does not know is skipped too.
	require.NoError(t, m.Apply([]byte{15<<3 | 2, 0x00}))
	require.NoError(t, m.Apply(nil))
	assert.Equal(t, world.TickNum(11), m.Tick())
}

func TestMirrorTickOrder(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	fresh := sync.NewMirror(w.catalog)
	require.ErrorIs(t, fresh.Apply(marshal(t, frameMsg(&worldv3.TickFrame{Tick: 1}))), sync.ErrNoBaseline)

	m := readyMirror(t, w)

	// A frame the baseline already covers, and a frame sent twice, are refused.
	require.ErrorIs(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{Tick: 10}))), sync.ErrStaleFrame)
	require.NoError(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{Tick: 11}))))
	require.ErrorIs(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{Tick: 11}))), sync.ErrStaleFrame)
	assert.Zero(t, m.Gaps())

	// The format lets a server skip a tick, so a hole is applied and counted, not refused.
	require.NoError(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{Tick: 15}))))
	assert.Equal(t, uint64(3), m.Skipped())
	assert.Equal(t, uint64(3), m.Gaps())
	require.NoError(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{Tick: 16}))))
	assert.Zero(t, m.Skipped())
	assert.Equal(t, uint64(3), m.Gaps())

	// A new baseline starts the count again.
	require.NoError(t, m.Apply(marshal(t, baselineMsg(&worldv3.Baseline{Tick: 20}))))
	assert.Zero(t, m.Gaps())
}

func TestMirrorBaselineParts(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := readyMirror(t, w)

	require.NoError(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{
		Tick:       11,
		Upserts:    []*worldv3.TableUpserts{pubRows(w, map[world.Entity]Pub{e1: {N: 1}})},
		Singletons: []*worldv3.SingletonUpsert{{TypeId: typeID[Score](w), Value: encode(w, Score{N: 8})}},
	}))))

	// The first part of a new baseline clears what the mirror held, vars included.
	require.NoError(t, m.Apply(marshal(t, baselineMsg(&worldv3.Baseline{
		Tick: 30, More: true,
		Tables: []*worldv3.TableUpserts{pubRows(w, map[world.Entity]Pub{e2: {N: 2}})},
	}))))
	assert.False(t, m.Ready())
	assert.False(t, sync.Has[Pub](m, e1))

	score, _ := sync.GetVar[Score](m)
	assert.Equal(t, Score{}, score)

	// Until the last part, a tick frame has nothing whole to apply to.
	require.ErrorIs(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{Tick: 31}))), sync.ErrNoBaseline)
	require.ErrorIs(t,
		m.Apply(marshal(t, baselineMsg(&worldv3.Baseline{Tick: 31}))),
		sync.ErrMalformed, "the parts of one baseline have one tick")

	require.NoError(t, m.Apply(marshal(t, baselineMsg(&worldv3.Baseline{
		Tick:   30,
		Tables: []*worldv3.TableUpserts{pubRows(w, map[world.Entity]Pub{e3: {N: 3}})},
	}))))
	assert.True(t, m.Ready())
	assert.True(t, sync.Has[Pub](m, e2), "a later part adds to an earlier one")
	assert.True(t, sync.Has[Pub](m, e3))
	assert.Equal(t, world.TickNum(30), m.Tick())
}

func TestMirrorHello(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := readyMirror(t, w)

	hello := func(h *worldv3.ServerHello) []byte {
		return marshal(t, &worldv3.ServerMessage{Kind: &worldv3.ServerMessage_Hello{Hello: h}})
	}

	_, known := m.StreamEpoch()
	assert.False(t, known)

	const statusOK = worldv3.HelloStatus_HELLO_STATUS_OK

	require.NoError(t, m.Apply(hello(&worldv3.ServerHello{Status: statusOK, StreamEpoch: 7, TickRate: 20})))

	epoch, known := m.StreamEpoch()
	assert.True(t, known)
	assert.Equal(t, uint64(7), epoch)
	assert.Equal(t, uint32(20), m.TickRate())
	assert.True(t, m.Ready(), "the first hello drops nothing")

	// The same epoch again keeps the state: the shard lost nothing.
	require.NoError(t, m.Apply(hello(&worldv3.ServerHello{Status: statusOK, StreamEpoch: 7})))
	assert.True(t, m.Ready())

	// Any status but OK is a refusal, a status this build does not know included.
	old := &worldv3.ServerHello{Status: worldv3.HelloStatus_HELLO_STATUS_UPDATE_REQUIRED, Message: "old"}
	require.ErrorIs(t, m.Apply(hello(old)), sync.ErrRefused)
	require.ErrorIs(t, m.Apply(hello(&worldv3.ServerHello{Status: 99})), sync.ErrRefused)
	require.ErrorIs(t, m.Apply(hello(&worldv3.ServerHello{})), sync.ErrRefused)
	assert.True(t, m.Ready())

	// Another stream epoch: ticks and entity IDs of the old one mean nothing now.
	require.NoError(t, m.Apply(hello(&worldv3.ServerHello{Status: statusOK, StreamEpoch: 8})))
	assert.False(t, m.Ready())
	assert.Zero(t, m.Tick())
}

// TestMirrorKeepsTheGoodbye: a goodbye changes nothing the mirror holds, and is there to be read
// until the next hello begins another session.
func TestMirrorKeepsTheGoodbye(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := readyMirror(t, w)
	require.NoError(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{
		Tick: 11, Upserts: []*worldv3.TableUpserts{pubRows(w, map[world.Entity]Pub{e1: {N: 1, Tag: "a"}})},
		Replies: []*worldv3.Reply{{Seq: 1, Code: worldv3.ReplyCode_REPLY_CODE_OK}},
	}))))
	require.Len(t, m.Replies(), 1)

	before := synctest.Held(m, w.catalog)

	_, said := m.Goodbye()
	assert.False(t, said)

	goodbye := &worldv3.Goodbye{Reason: worldv3.GoodbyeReason_GOODBYE_REASON_LAGGED, Message: "behind"}
	encodedGoodbye := marshal(t, &worldv3.ServerMessage{Kind: &worldv3.ServerMessage_Goodbye{Goodbye: goodbye}})

	peeked, ok := sync.GoodbyeIn(encodedGoodbye)
	require.True(t, ok)
	assert.True(t, proto.Equal(goodbye, peeked))

	require.NoError(t, m.Apply(encodedGoodbye))

	got, said := m.Goodbye()
	require.True(t, said)
	assert.True(t, proto.Equal(goodbye, got))
	assert.Empty(t, synctest.Diff(w.catalog, before, synctest.Held(m, w.catalog)), "a goodbye changed the state")
	assert.True(t, m.Ready())
	// It brings nothing to read: a caller that reads after every Apply does not see the frame's
	// reply a second time.
	assert.Empty(t, m.Replies())
	assert.Empty(t, m.Events())

	// A reason this build does not know is kept as it came.
	require.NoError(t, m.Apply(marshal(t, &worldv3.ServerMessage{Kind: &worldv3.ServerMessage_Goodbye{
		Goodbye: &worldv3.Goodbye{Reason: 99},
	}})))

	got, _ = m.Goodbye()
	assert.Equal(t, worldv3.GoodbyeReason(99), got.GetReason())

	// The next hello begins another session, which has said no goodbye.
	require.NoError(t, m.Apply(marshal(t, &worldv3.ServerMessage{Kind: &worldv3.ServerMessage_Hello{
		Hello: &worldv3.ServerHello{Status: worldv3.HelloStatus_HELLO_STATUS_OK, StreamEpoch: 7},
	}})))

	_, said = m.Goodbye()
	assert.False(t, said)
}

// TestMirrorHelloBeginsASession: a mirror kept across sessions does not show the events and
// replies of the last frame of one session as those of the next, and it carries the reconnect
// token from each ServerHello to the ClientHello that opens the session after it.
func TestMirrorHelloBeginsASession(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	hello := func(h *worldv3.ServerHello) []byte {
		return marshal(t, &worldv3.ServerMessage{Kind: &worldv3.ServerMessage_Hello{Hello: h}})
	}

	const statusOK = worldv3.HelloStatus_HELLO_STATUS_OK

	// A client that has just started asks for a sequence space of its own: it holds no token, and
	// its hello names none.
	first := sync.NewMirror(w.catalog).Hello()
	hash := w.catalog.SchemaHash()

	assert.Equal(t, w.catalog.Epoch(), first.GetProtocolEpoch())
	assert.Equal(t, hash[:], first.GetSchemaHash())
	assert.Zero(t, first.GetStreamEpoch())
	assert.Empty(t, first.GetReconnectToken())

	m := readyMirror(t, w)
	assert.Nil(t, m.ReconnectToken())

	require.NoError(t, m.Apply(hello(&worldv3.ServerHello{
		Status: statusOK, StreamEpoch: 7, ReconnectToken: []byte("token-1"),
	})))
	assert.Equal(t, []byte("token-1"), m.ReconnectToken())

	next := m.Hello()
	assert.Equal(t, uint64(7), next.GetStreamEpoch())
	assert.Equal(t, []byte("token-1"), next.GetReconnectToken())

	require.NoError(t, m.Apply(marshal(t, frameMsg(&worldv3.TickFrame{
		Tick:    11,
		Events:  []*worldv3.Event{{TypeId: typeID[Shout](w), Payload: encode(w, Shout{})}},
		Replies: []*worldv3.Reply{{Seq: 1, Code: worldv3.ReplyCode_REPLY_CODE_OK}},
		Reset_:  true,
	}))))
	require.Len(t, m.Events(), 1)
	require.Len(t, m.Replies(), 1)
	require.True(t, m.WasReset())

	// The next session's hello, in the same stream epoch: the state stays, and what the last frame
	// of the session before it delivered is not delivered again.
	require.NoError(t, m.Apply(hello(&worldv3.ServerHello{
		Status: statusOK, StreamEpoch: 7, ReconnectToken: []byte("token-2"),
	})))
	assert.Empty(t, m.Events())
	assert.Empty(t, m.Replies())
	assert.False(t, m.WasReset())
	assert.Zero(t, m.Skipped())
	assert.True(t, m.Ready())
	assert.Equal(t, world.TickNum(11), m.Tick())
	assert.Equal(t, []byte("token-2"), m.ReconnectToken())

	// A refusal changes nothing, the token included.
	require.ErrorIs(t, m.Apply(hello(&worldv3.ServerHello{ReconnectToken: []byte("token-3")})), sync.ErrRefused)
	assert.Equal(t, []byte("token-2"), m.ReconnectToken())

	// A shard from before the token sends none, and the client's next hello says so.
	require.NoError(t, m.Apply(hello(&worldv3.ServerHello{Status: statusOK, StreamEpoch: 7})))
	assert.Empty(t, m.ReconnectToken())
	assert.Empty(t, m.Hello().GetReconnectToken())
}

// TestMirrorSequenceSpaceKept: a hello tells the client whether its commands are still counted in
// the sequence space it was in, which is what decides between sending its waiting commands again
// and giving them up. The four rows of FRAME.md's table: the same token under the same stream
// epoch keeps the space; under another stream epoch it keeps it too, but never when the token has
// no bytes; another token never does.
func TestMirrorSequenceSpaceKept(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	hello := func(epoch uint64, token string) []byte {
		h := &worldv3.ServerHello{Status: worldv3.HelloStatus_HELLO_STATUS_OK, StreamEpoch: epoch}
		if token != "" {
			h.ReconnectToken = []byte(token)
		}

		return marshal(t, &worldv3.ServerMessage{Kind: &worldv3.ServerMessage_Hello{Hello: h}})
	}

	type step struct {
		epoch uint64
		token string
		kept  bool
	}

	cases := []struct {
		name  string
		steps []step
	}{
		{name: "a shard that sends a token", steps: []step{
			// The first hello of a client's life begins a space.
			{epoch: 7, token: "one", kept: false},
			{epoch: 7, token: "one", kept: true},
			// The shard started again, and still has the space.
			{epoch: 8, token: "one", kept: true},
			{epoch: 8, token: "one", kept: true},
			// It started again, and has not.
			{epoch: 9, token: "two", kept: false},
			// Another instance took the identity over.
			{epoch: 9, token: "three", kept: false},
			{epoch: 9, token: "three", kept: true},
		}},
		{name: "a shard from before the token", steps: []step{
			{epoch: 7, token: "", kept: false},
			// No token on two streams running is the same space, in one stream epoch.
			{epoch: 7, token: "", kept: true},
			// Under another, a shard that sends no token remembers nothing.
			{epoch: 8, token: "", kept: false},
			{epoch: 8, token: "", kept: true},
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m := sync.NewMirror(w.catalog)

			assert.False(t, m.SequenceSpaceKept(), "before any hello")

			for i, s := range tc.steps {
				require.NoError(t, m.Apply(hello(s.epoch, s.token)))
				assert.Equal(t, s.kept, m.SequenceSpaceKept(), "hello %d: epoch %d, token %q", i, s.epoch, s.token)

				epoch, ok := m.StreamEpoch()
				require.True(t, ok)
				assert.Equal(t, s.epoch, epoch)
			}

			// A refusal says nothing of the space, and changes nothing.
			before := m.SequenceSpaceKept()

			require.ErrorIs(t, m.Apply(marshal(t, &worldv3.ServerMessage{Kind: &worldv3.ServerMessage_Hello{
				Hello: &worldv3.ServerHello{StreamEpoch: 99, ReconnectToken: []byte("other")},
			}})), sync.ErrRefused)
			assert.Equal(t, before, m.SequenceSpaceKept())
		})
	}
}
