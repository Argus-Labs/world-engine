package replica_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica/replicatest"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// encode returns the wire encoding of a registered value.
func encode[T any](w *world, v T) []byte {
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

func baselineMsg(baseline *cardinalv2.Baseline) *cardinalv2.ServerMessage {
	return &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Baseline{Baseline: baseline}}
}

func frameMsg(frame *cardinalv2.TickFrame) *cardinalv2.ServerMessage {
	return &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Tick{Tick: frame}}
}

func pubRows(w *world, rows map[cardinal.Entity]Pub) *cardinalv2.TableUpserts {
	up := &cardinalv2.TableUpserts{TypeId: typeID[Pub](w)}

	keys := make([]cardinal.Entity, 0, len(rows))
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

func pubDeletes(w *world, entities ...cardinal.Entity) *cardinalv2.TableDeletes {
	del := &cardinalv2.TableDeletes{TypeId: typeID[Pub](w)}
	for _, e := range entities {
		del.Indexes = append(del.Indexes, e.Index())
		del.Generations = append(del.Generations, e.Generation())
	}

	return del
}

// readyMirror returns a mirror that holds an empty baseline of tick 10.
func readyMirror(t *testing.T, w *world) *replica.Mirror {
	t.Helper()

	m := replica.NewMirror(w.catalog)
	require.NoError(t, m.Apply(marshal(t, baselineMsg(&cardinalv2.Baseline{Tick: 10}))))
	require.True(t, m.Ready())

	return m
}

const (
	e1 = cardinal.Entity(1<<32 | 1)
	e2 = cardinal.Entity(2<<32 | 1)
	e3 = cardinal.Entity(3<<32 | 7)
)

func TestMirrorAppliesSectionsInFieldOrder(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	// One frame's sections, each encoded on its own: a TickFrame may arrive with them in any
	// order, and split, which is how the builder sends a session its shared and its own part.
	tick := marshal(t, &cardinalv2.TickFrame{Tick: 11})
	upserts := marshal(t, &cardinalv2.TickFrame{Upserts: []*cardinalv2.TableUpserts{
		pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}, e2: {N: 2}}),
	}})
	single := marshal(t, &cardinalv2.TickFrame{Singletons: []*cardinalv2.SingletonUpsert{
		{TypeId: typeID[Score](w), Value: encode(w, Score{N: 3})},
	}})
	events := marshal(t, &cardinalv2.TickFrame{Events: []*cardinalv2.EventBatch{
		{TypeId: typeID[Seen](w), Payloads: [][]byte{encode(w, Seen{Entity: e1, N: 4})}},
	}})
	deletes := marshal(t, &cardinalv2.TickFrame{Deletes: []*cardinalv2.TableDeletes{pubDeletes(w, e1)}})
	replies := marshal(t, &cardinalv2.TickFrame{
		Replies: []*cardinalv2.Reply{{Seq: 5, Code: cardinalv2.ReplyCode_REPLY_CODE_OK}},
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

			m.OnEvent(func(replica.Event) {
				score, _ := replica.GetSingleton[Score](m)
				scoreAtEvent = append(scoreAtEvent, score)
				rowAtEvent = append(rowAtEvent, replica.Has[Pub](m, e1))
			})

			// ServerMessage.tick is field 3, length-delimited.
			body := slices.Concat(order...)
			msg := protowire.AppendBytes(protowire.AppendTag(nil, 3, protowire.BytesType), body)
			require.NoError(t, m.Apply(msg))

			// The delete of e1 is applied after its upsert, wherever it stood on the wire; the
			// event saw the upserted row and the new singleton.
			assert.False(t, replica.Has[Pub](m, e1))
			assert.Equal(t, []any{Score{N: 3}}, scoreAtEvent)
			assert.Equal(t, []any{true}, rowAtEvent)

			row, ok := replica.Get[Pub](m, e2)
			require.True(t, ok)
			assert.Equal(t, Pub{N: 2}, row)
			assert.Equal(t, cardinal.TickNum(11), m.Tick())
			assert.Len(t, m.Replies(), 1)
		})
	}
}

func TestMirrorTypedReads(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := replica.NewMirror(w.catalog)

	require.NoError(t, m.Apply(marshal(t, baselineMsg(&cardinalv2.Baseline{
		Tick:   4,
		Tables: []*cardinalv2.TableUpserts{pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}, e2: {N: 2}, e3: {N: 3}})},
	}))))

	assert.Equal(t, 3, replica.Len[Pub](m))
	assert.Zero(t, replica.Len[Own](m))
	assert.Zero(t, replica.Len[Shout](m), "an event type is not a table")
	assert.True(t, replica.Has[Pub](m, e3))
	assert.False(t, replica.Has[Pub](m, cardinal.Entity(3<<32|6)), "another generation is another entity")

	_, ok := replica.Get[Shout](m, e1)
	assert.False(t, ok)

	_, ok = replica.GetSingleton[Pub](m)
	assert.False(t, ok, "a table is not a singleton")

	score, ok := replica.GetSingleton[Score](m)
	assert.True(t, ok)
	assert.Equal(t, Score{}, score, "a singleton nothing has set is zero")

	got := maps.Collect(replica.All[Pub](m))

	assert.Equal(t, map[cardinal.Entity]Pub{e1: {N: 1}, e2: {N: 2}, e3: {N: 3}}, got)

	for range replica.All[Pub](m) {
		break // stopping early is fine
	}

	for range replica.All[Shout](m) {
		t.Fatal("an event type has no rows")
	}

	// A delete fills the hole with the last row; the rest stay readable.
	require.NoError(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{
		Tick:    5,
		Deletes: []*cardinalv2.TableDeletes{pubDeletes(w, e1, cardinal.Entity(9<<32|1))},
	}))))
	assert.Equal(t, 2, replica.Len[Pub](m))

	row, ok := replica.Get[Pub](m, e3)
	require.True(t, ok)
	assert.Equal(t, Pub{N: 3}, row)
}

func TestMirrorRefusesMalformedFramesWhole(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	good := pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}})

	short := pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}, e2: {N: 2}})
	short.Rows = short.GetRows()[:1]

	noGen := pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}})
	noGen.Generations = nil

	zero := pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}})
	zero.Generations[0] = 0

	garbage := pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}})
	garbage.Rows[0] = []byte{0xff, 0xff, 0xff}

	wrongKind := pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}})
	wrongKind.TypeId = typeID[Shout](w)

	rows := []*cardinalv2.TableUpserts{good}

	cases := map[string]*cardinalv2.TickFrame{
		"fewer rows than keys":       {Tick: 11, Upserts: []*cardinalv2.TableUpserts{good, short}},
		"no generations":             {Tick: 11, Upserts: []*cardinalv2.TableUpserts{good, noGen}},
		"entity zero":                {Tick: 11, Upserts: []*cardinalv2.TableUpserts{good, zero}},
		"a row that does not decode": {Tick: 11, Upserts: []*cardinalv2.TableUpserts{good, garbage}},
		"an event type as a table":   {Tick: 11, Upserts: []*cardinalv2.TableUpserts{good, wrongKind}},
		"a singleton that does not decode": {Tick: 11, Upserts: rows, Singletons: []*cardinalv2.SingletonUpsert{
			{TypeId: typeID[Score](w), Value: []byte{0xff}},
		}},
		"a table as a singleton": {Tick: 11, Upserts: rows, Singletons: []*cardinalv2.SingletonUpsert{
			{TypeId: typeID[Pub](w)},
		}},
		"an event that does not decode": {Tick: 11, Upserts: rows, Events: []*cardinalv2.EventBatch{
			{TypeId: typeID[Shout](w), Payloads: [][]byte{{0xff}}},
		}},
		"a table as an event": {Tick: 11, Upserts: rows, Events: []*cardinalv2.EventBatch{
			{TypeId: typeID[Pub](w), Payloads: [][]byte{nil}},
		}},
		"deletes of different lengths": {Tick: 11, Upserts: rows, Deletes: []*cardinalv2.TableDeletes{
			{TypeId: typeID[Pub](w), Indexes: []uint32{1, 2}, Generations: []uint32{1}},
		}},
	}

	for name, frame := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			m := readyMirror(t, w)
			before := replicatest.Held(m, w.catalog)

			require.ErrorIs(t, m.Apply(marshal(t, frameMsg(frame))), replica.ErrMalformed)

			// Nothing of the frame was applied, not even the table that was well formed.
			assert.Empty(t, replicatest.Diff(w.catalog, before, replicatest.Held(m, w.catalog)))
			assert.Equal(t, cardinal.TickNum(10), m.Tick())
		})
	}

	m := readyMirror(t, w)
	require.ErrorIs(t, m.Apply([]byte{0x1a, 0x05, 0x01}), replica.ErrMalformed, "bytes that are not a message")

	// The same checks hold for a baseline.
	require.ErrorIs(t,
		m.Apply(marshal(t, baselineMsg(&cardinalv2.Baseline{Tick: 12, Tables: []*cardinalv2.TableUpserts{short}}))),
		replica.ErrMalformed)
	require.ErrorIs(t,
		m.Apply(marshal(t, baselineMsg(&cardinalv2.Baseline{Tick: 12, Singletons: []*cardinalv2.SingletonUpsert{
			{TypeId: typeID[Score](w), Value: []byte{0xff}},
		}}))),
		replica.ErrMalformed)
	assert.True(t, m.Ready())
	assert.Equal(t, cardinal.TickNum(10), m.Tick())
}

func TestMirrorSkipsWhatItDoesNotKnow(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := readyMirror(t, w)

	const unknown = 9999

	require.NoError(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{
		Tick: 11,
		Upserts: []*cardinalv2.TableUpserts{
			{TypeId: unknown, Indexes: []uint32{1}, Generations: []uint32{1}, Rows: [][]byte{{0xff}}},
			pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}}),
		},
		Singletons: []*cardinalv2.SingletonUpsert{{TypeId: unknown, Value: []byte{0xff}}},
		Events:     []*cardinalv2.EventBatch{{TypeId: unknown, Payloads: [][]byte{{0xff}}}},
		Deletes:    []*cardinalv2.TableDeletes{{TypeId: unknown, Indexes: []uint32{1}, Generations: []uint32{1}}},
		Replies:    []*cardinalv2.Reply{{Seq: 1, Code: 77}},
	}))))

	assert.True(t, replica.Has[Pub](m, e1))
	assert.Empty(t, m.Events())
	require.Len(t, m.Replies(), 1)
	assert.False(t, m.Replies()[0].OK(), "a reply code the client does not know is a failure")

	// A message of a kind this build does not know is skipped too.
	require.NoError(t, m.Apply([]byte{15<<3 | 2, 0x00}))
	require.NoError(t, m.Apply(nil))
	assert.Equal(t, cardinal.TickNum(11), m.Tick())
}

func TestMirrorTickOrder(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	fresh := replica.NewMirror(w.catalog)
	require.ErrorIs(t, fresh.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{Tick: 1}))), replica.ErrNoBaseline)

	m := readyMirror(t, w)

	// A frame the baseline already covers, and a frame sent twice, are refused.
	require.ErrorIs(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{Tick: 10}))), replica.ErrStaleFrame)
	require.NoError(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{Tick: 11}))))
	require.ErrorIs(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{Tick: 11}))), replica.ErrStaleFrame)
	assert.Zero(t, m.Gaps())

	// The format lets a server skip a tick, so a hole is applied and counted, not refused.
	require.NoError(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{Tick: 15}))))
	assert.Equal(t, uint64(3), m.Skipped())
	assert.Equal(t, uint64(3), m.Gaps())
	require.NoError(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{Tick: 16}))))
	assert.Zero(t, m.Skipped())
	assert.Equal(t, uint64(3), m.Gaps())

	// A new baseline starts the count again.
	require.NoError(t, m.Apply(marshal(t, baselineMsg(&cardinalv2.Baseline{Tick: 20}))))
	assert.Zero(t, m.Gaps())
}

func TestMirrorBaselineParts(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := readyMirror(t, w)

	require.NoError(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{
		Tick:       11,
		Upserts:    []*cardinalv2.TableUpserts{pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}})},
		Singletons: []*cardinalv2.SingletonUpsert{{TypeId: typeID[Score](w), Value: encode(w, Score{N: 8})}},
	}))))

	// The first part of a new baseline clears what the mirror held, singletons included.
	require.NoError(t, m.Apply(marshal(t, baselineMsg(&cardinalv2.Baseline{
		Tick: 30, More: true,
		Tables: []*cardinalv2.TableUpserts{pubRows(w, map[cardinal.Entity]Pub{e2: {N: 2}})},
	}))))
	assert.False(t, m.Ready())
	assert.False(t, replica.Has[Pub](m, e1))

	score, _ := replica.GetSingleton[Score](m)
	assert.Equal(t, Score{}, score)

	// Until the last part, a tick frame has nothing whole to apply to.
	require.ErrorIs(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{Tick: 31}))), replica.ErrNoBaseline)
	require.ErrorIs(t,
		m.Apply(marshal(t, baselineMsg(&cardinalv2.Baseline{Tick: 31}))),
		replica.ErrMalformed, "the parts of one baseline have one tick")

	require.NoError(t, m.Apply(marshal(t, baselineMsg(&cardinalv2.Baseline{
		Tick:   30,
		Tables: []*cardinalv2.TableUpserts{pubRows(w, map[cardinal.Entity]Pub{e3: {N: 3}})},
	}))))
	assert.True(t, m.Ready())
	assert.True(t, replica.Has[Pub](m, e2), "a later part adds to an earlier one")
	assert.True(t, replica.Has[Pub](m, e3))
	assert.Equal(t, cardinal.TickNum(30), m.Tick())
}

func TestMirrorHello(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := readyMirror(t, w)

	hello := func(h *cardinalv2.ServerHello) []byte {
		return marshal(t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{Hello: h}})
	}

	_, known := m.StreamEpoch()
	assert.False(t, known)

	const statusOK = cardinalv2.HelloStatus_HELLO_STATUS_OK

	require.NoError(t, m.Apply(hello(&cardinalv2.ServerHello{Status: statusOK, StreamEpoch: 7, TickRate: 20})))

	epoch, known := m.StreamEpoch()
	assert.True(t, known)
	assert.Equal(t, uint64(7), epoch)
	assert.Equal(t, uint32(20), m.TickRate())
	assert.True(t, m.Ready(), "the first hello drops nothing")

	// The same epoch again keeps the state: the shard lost nothing.
	require.NoError(t, m.Apply(hello(&cardinalv2.ServerHello{Status: statusOK, StreamEpoch: 7})))
	assert.True(t, m.Ready())

	// Any status but OK is a refusal, a status this build does not know included.
	old := &cardinalv2.ServerHello{Status: cardinalv2.HelloStatus_HELLO_STATUS_UPDATE_REQUIRED, Message: "old"}
	require.ErrorIs(t, m.Apply(hello(old)), replica.ErrRefused)
	require.ErrorIs(t, m.Apply(hello(&cardinalv2.ServerHello{Status: 99})), replica.ErrRefused)
	require.ErrorIs(t, m.Apply(hello(&cardinalv2.ServerHello{})), replica.ErrRefused)
	assert.True(t, m.Ready())

	// Another stream epoch: ticks and entity IDs of the old one mean nothing now.
	require.NoError(t, m.Apply(hello(&cardinalv2.ServerHello{Status: statusOK, StreamEpoch: 8})))
	assert.False(t, m.Ready())
	assert.Zero(t, m.Tick())
}

// TestMirrorKeepsTheGoodbye: a goodbye changes nothing the mirror holds, and is there to be read
// until the next hello begins another session.
func TestMirrorKeepsTheGoodbye(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	m := readyMirror(t, w)
	require.NoError(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{
		Tick: 11, Upserts: []*cardinalv2.TableUpserts{pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1, Tag: "a"}})},
		Replies: []*cardinalv2.Reply{{Seq: 1, Code: cardinalv2.ReplyCode_REPLY_CODE_OK}},
	}))))
	require.Len(t, m.Replies(), 1)

	before := replicatest.Held(m, w.catalog)

	_, said := m.Goodbye()
	assert.False(t, said)

	goodbye := &cardinalv2.Goodbye{Reason: cardinalv2.GoodbyeReason_GOODBYE_REASON_LAGGED, Message: "behind"}
	require.NoError(
		t,
		m.Apply(marshal(t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Goodbye{Goodbye: goodbye}})),
	)

	got, said := m.Goodbye()
	require.True(t, said)
	assert.True(t, proto.Equal(goodbye, got))
	assert.Empty(t, replicatest.Diff(w.catalog, before, replicatest.Held(m, w.catalog)), "a goodbye changed the state")
	assert.True(t, m.Ready())
	// It brings nothing to read: a caller that reads after every Apply does not see the frame's
	// reply a second time.
	assert.Empty(t, m.Replies())
	assert.Empty(t, m.Events())

	// A reason this build does not know is kept as it came.
	require.NoError(t, m.Apply(marshal(t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Goodbye{
		Goodbye: &cardinalv2.Goodbye{Reason: 99},
	}})))

	got, _ = m.Goodbye()
	assert.Equal(t, cardinalv2.GoodbyeReason(99), got.GetReason())

	// The next hello begins another session, which has said no goodbye.
	require.NoError(t, m.Apply(marshal(t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{
		Hello: &cardinalv2.ServerHello{Status: cardinalv2.HelloStatus_HELLO_STATUS_OK, StreamEpoch: 7},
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

	hello := func(h *cardinalv2.ServerHello) []byte {
		return marshal(t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{Hello: h}})
	}

	const statusOK = cardinalv2.HelloStatus_HELLO_STATUS_OK

	// A client that has just started asks for a sequence space of its own: it holds no token, and
	// its hello names none.
	first := replica.NewMirror(w.catalog).Hello()
	hash := w.catalog.SchemaHash()

	assert.Equal(t, w.catalog.Epoch(), first.GetProtocolEpoch())
	assert.Equal(t, hash[:], first.GetSchemaHash())
	assert.Zero(t, first.GetStreamEpoch())
	assert.Empty(t, first.GetReconnectToken())

	m := readyMirror(t, w)
	assert.Nil(t, m.ReconnectToken())

	require.NoError(t, m.Apply(hello(&cardinalv2.ServerHello{
		Status: statusOK, StreamEpoch: 7, ReconnectToken: []byte("token-1"),
	})))
	assert.Equal(t, []byte("token-1"), m.ReconnectToken())

	next := m.Hello()
	assert.Equal(t, uint64(7), next.GetStreamEpoch())
	assert.Equal(t, []byte("token-1"), next.GetReconnectToken())

	require.NoError(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{
		Tick:    11,
		Events:  []*cardinalv2.EventBatch{{TypeId: typeID[Shout](w), Payloads: [][]byte{encode(w, Shout{})}}},
		Replies: []*cardinalv2.Reply{{Seq: 1, Code: cardinalv2.ReplyCode_REPLY_CODE_OK}},
		Reset_:  true,
	}))))
	require.Len(t, m.Events(), 1)
	require.Len(t, m.Replies(), 1)
	require.True(t, m.WasReset())

	// The next session's hello, in the same stream epoch: the state stays, and what the last frame
	// of the session before it delivered is not delivered again.
	require.NoError(t, m.Apply(hello(&cardinalv2.ServerHello{
		Status: statusOK, StreamEpoch: 7, ReconnectToken: []byte("token-2"),
	})))
	assert.Empty(t, m.Events())
	assert.Empty(t, m.Replies())
	assert.False(t, m.WasReset())
	assert.Zero(t, m.Skipped())
	assert.True(t, m.Ready())
	assert.Equal(t, cardinal.TickNum(11), m.Tick())
	assert.Equal(t, []byte("token-2"), m.ReconnectToken())

	// A refusal changes nothing, the token included.
	require.ErrorIs(t, m.Apply(hello(&cardinalv2.ServerHello{ReconnectToken: []byte("token-3")})), replica.ErrRefused)
	assert.Equal(t, []byte("token-2"), m.ReconnectToken())

	// A shard from before the token sends none, and the client's next hello says so.
	require.NoError(t, m.Apply(hello(&cardinalv2.ServerHello{Status: statusOK, StreamEpoch: 7})))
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
		h := &cardinalv2.ServerHello{Status: cardinalv2.HelloStatus_HELLO_STATUS_OK, StreamEpoch: epoch}
		if token != "" {
			h.ReconnectToken = []byte(token)
		}

		return marshal(t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{Hello: h}})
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

			m := replica.NewMirror(w.catalog)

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

			require.ErrorIs(t, m.Apply(marshal(t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{
				Hello: &cardinalv2.ServerHello{StreamEpoch: 99, ReconnectToken: []byte("other")},
			}})), replica.ErrRefused)
			assert.Equal(t, before, m.SequenceSpaceKept())
		})
	}
}

// TestMirrorReplyBatch: a reply batch (ServerMessage member 4) carries the replies to durable
// commands outside the frames. It changes nothing but Replies, each of which names the tick that
// answered its command, and it leaves the tick where it is. What the frame before it delivered is
// not delivered again, and neither is the batch's by a message of a kind this build does not
// know. Before a complete baseline a batch is refused like a frame, and changes nothing.
func TestMirrorReplyBatch(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	batch := func(replies ...*cardinalv2.Reply) []byte {
		return marshal(t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Replies{
			Replies: &cardinalv2.ReplyBatch{Replies: replies},
		}})
	}

	ok, rejected := cardinalv2.ReplyCode_REPLY_CODE_OK, cardinalv2.ReplyCode_REPLY_CODE_REJECTED

	// Before any baseline, and between the parts of one.
	fresh := replica.NewMirror(w.catalog)
	require.ErrorIs(t, fresh.Apply(batch(&cardinalv2.Reply{Seq: 1, Code: ok, Tick: 3})), replica.ErrNoBaseline)

	require.NoError(t, fresh.Apply(marshal(t, baselineMsg(&cardinalv2.Baseline{Tick: 10, More: true}))))
	require.ErrorIs(t, fresh.Apply(batch(&cardinalv2.Reply{Seq: 1, Code: ok, Tick: 3})), replica.ErrNoBaseline)
	assert.Empty(t, fresh.Replies())
	assert.False(t, fresh.Ready())

	m := readyMirror(t, w)

	require.NoError(t, m.Apply(marshal(t, frameMsg(&cardinalv2.TickFrame{
		Tick:    11,
		Upserts: []*cardinalv2.TableUpserts{pubRows(w, map[cardinal.Entity]Pub{e1: {N: 1}})},
		Events:  []*cardinalv2.EventBatch{{TypeId: typeID[Shout](w), Payloads: [][]byte{encode(w, Shout{})}}},
		Replies: []*cardinalv2.Reply{{Seq: 2, Code: ok}},
		Reset_:  true,
	}))))
	require.Len(t, m.Events(), 1)
	assert.Equal(t, []replica.Reply{{Seq: 2, Code: ok}}, m.Replies(), "a reply of a frame names no tick")

	require.NoError(t, m.Apply(batch(
		&cardinalv2.Reply{Seq: 1, Code: ok, Tick: 11},
		&cardinalv2.Reply{Seq: 3, Code: rejected, Message: "sold out", Tick: 11},
	)))

	assert.Equal(t, []replica.Reply{
		{Seq: 1, Code: ok, Tick: 11},
		{Seq: 3, Code: rejected, Message: "sold out", Tick: 11},
	}, m.Replies())
	assert.Empty(t, m.Events(), "the frame's events are not the batch's")
	assert.False(t, m.WasReset())
	assert.Equal(t, cardinal.TickNum(11), m.Tick())
	assert.True(t, replica.Has[Pub](m, e1))

	// A kind this build does not know brings nothing, and takes the batch's replies with it.
	require.NoError(t, m.Apply([]byte{15<<3 | 2, 0x00}))
	assert.Empty(t, m.Replies())
	assert.Equal(t, cardinal.TickNum(11), m.Tick())
}
