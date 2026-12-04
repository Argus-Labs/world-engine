package cardinal

import (
	"bytes"
	"context"
	"math"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/testutils"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

type wireIdemCmd struct {
	Idempotent

	Ability string
}

func (wireIdemCmd) Name() string { return "wire_idem_cmd" }

// A CommandID survives the real path without loss in both directions: a client's MessagePack
// payload decoded by the command queue, as SendCommand enqueues it, and the command_rejected
// payload, read by a decoder that knows no Go types. A client encoder may write an unsigned value
// in any width, or a nonnegative value as a signed int64.
func TestIdempotent_CommandIDSurvivesTheWireEncoding(t *testing.T) {
	t.Parallel()

	type form struct {
		name   string
		encode func(*msgpack.Encoder, uint64) error
		ids    []uint64
	}

	forms := []form{
		{"compact", (*msgpack.Encoder).EncodeUint, []uint64{1, 127, 128, 1 << 16, 1<<53 + 1, 1 << 63, math.MaxUint64}},
		{"uint8", func(e *msgpack.Encoder, v uint64) error { return e.EncodeUint8(uint8(v)) }, []uint64{1, 255}},
		{"uint16", func(e *msgpack.Encoder, v uint64) error { return e.EncodeUint16(uint16(v)) }, []uint64{65535}},
		{
			"uint32",
			func(e *msgpack.Encoder, v uint64) error { return e.EncodeUint32(uint32(v)) },
			[]uint64{math.MaxUint32},
		},
		{"uint64", (*msgpack.Encoder).EncodeUint64, []uint64{1, 1<<53 + 1, 1 << 63, math.MaxUint64}},
		{
			"int64",
			func(e *msgpack.Encoder, v uint64) error { return e.EncodeInt64(int64(v)) },
			[]uint64{1, 1<<53 + 1, math.MaxInt64},
		},
	}

	fixture := newServiceFixture(t, testutils.NewRand(t), false)
	w := fixture.world
	w.RegisterCommand[wireIdemCmd](FromShards) // A player's copy is rejected, so the ID comes back.

	for _, fm := range forms {
		for _, id := range fm.ids {
			var buf bytes.Buffer

			e := msgpack.NewEncoder(&buf)
			require.NoError(t, e.EncodeMapLen(2))
			require.NoError(t, e.EncodeString("Ability"))
			require.NoError(t, e.EncodeString("fireball"))
			require.NoError(t, e.EncodeString("CommandID"))
			require.NoError(t, fm.encode(e, id))
			require.NoError(t, w.commands.enqueue(t.Context(),
				&iscv1.Command{Name: "wire_idem_cmd", Address: w.address, Payload: buf.Bytes()},
				playerSender("bob")))

			w.commands.drain()

			var got []CommandRejected

			w.commands.retain(func(cmd commandRecord) bool {
				c, ok := cmd.payload.(idempotentCommand)
				require.True(t, ok, "the queue decoded %T", cmd.payload)
				got = append(got, CommandRejected{Command: cmd.name, CommandID: c.idempotentID()})

				return false
			})
			require.Len(t, got, 1, "%s %d", fm.name, id)
			assert.Equal(t, id, got[0].CommandID, "%s %d: the queue decodes the ID exactly", fm.name, id)

			data, err := serializeValue(got[0])
			require.NoError(t, err)

			var payload map[string]any
			require.NoError(t, msgpack.Unmarshal(data, &payload))
			assert.Equal(t, id, payload["CommandID"], "%s %d: the rejection names the ID exactly", fm.name, id)
		}
	}
}

// A command that embeds Idempotent carries CommandID as a top-level field, both on the wire and in
// the schema the debug catalog gives clients, so a generated client sets it beside its own fields.
func TestIdempotent_CommandIDIsTopLevelInSchemaAndWire(t *testing.T) {
	t.Parallel()

	v := wireIdemCmd{CommandID: 42, Ability: "fireball"}
	c := newIntrospectCatalog()
	require.NoError(t, c.register(introspectCommand, v.Name(), v))
	require.NoError(t, c.finalize())

	root := c.commands()[0].GetJsonSchema().AsMap()
	properties, ok := resolveSchemaRef(t, root, root)["properties"].(map[string]any)
	require.True(t, ok)

	data, err := serializeValue(v)
	require.NoError(t, err)

	var wire map[string]any
	require.NoError(t, msgpack.Unmarshal(data, &wire))

	assert.Equal(t, map[string]any{"Ability": "fireball", "CommandID": uint64(42)}, wire)
	assert.Len(t, properties, 2)
	assert.Contains(t, properties, "CommandID")
	assert.Contains(t, properties, "Ability")
}

// rewindEffect is the ECS effect of one admitted rewindCmd: one entity per applied copy, so
// snapshots and restores roll it back like game state.
type rewindEffect struct {
	ID uint64
}

func (rewindEffect) Name() string { return "rewind_effect" }

type rewindCmd struct {
	Idempotent
}

func (rewindCmd) Name() string { return "rewind_cmd" }

// rewindClock gives every tick a fresh wall-clock second, independent of the tick height, which
// reset and restore rewind. Every scenario stays well inside the 30 s memory age.
type rewindClock struct{ n int64 }

func (c *rewindClock) next() time.Time {
	c.n++
	return time.Unix(1_000_000+c.n, 0)
}

const rewindSnapshotRate = 2 // A tick at an even height writes a snapshot

// newRewindWorld returns an initialized world whose system applies every admitted rewindCmd as a
// new entity, on in-memory snapshot storage.
func newRewindWorld(t *testing.T) (*World, Component[rewindEffect]) {
	t.Helper()

	w := newTestWorld(t)
	w.options.SnapshotRate = rewindSnapshotRate
	eff := w.RegisterComponent[rewindEffect]()
	cmds := w.RegisterCommand[rewindCmd]()
	w.AddSystem(func(w *World) {
		for cmd := range cmds.All() {
			eff.Set(w.Create(), rewindEffect{ID: cmd.Payload.CommandID})
		}
	})
	w.init()

	return w, eff
}

func sendRewind(t *testing.T, w *World, id uint64) {
	t.Helper()

	payload, err := serializeValue(rewindCmd{Idempotent{CommandID: id}})
	require.NoError(t, err)
	require.NoError(t, w.commands.enqueue(context.Background(),
		&iscv1.Command{Name: rewindCmd{}.Name(), Address: w.address, Payload: payload}, playerSender("p")))
}

func countRewind(eff Component[rewindEffect], id uint64) int {
	n := 0

	for _, e := range eff.All() {
		if e.ID == id {
			n++
		}
	}

	return n
}

// restartRewindWorld is a process restart: a new World on old's storage, init, then restore, as run
// does.
func restartRewindWorld(t *testing.T, old *World) (*World, Component[rewindEffect]) {
	t.Helper()

	w, eff := newRewindWorld(t)
	w.useSyncSnapshotStorage(old.snapshotStorage)
	require.NoError(t, w.restore(context.Background()))

	return w, eff
}

// The command-ID memory rewinds with the world state: a retry is judged after a restore, restart or
// reset as it would have been against the state it lands in. A retry whose effect the rewind rolled
// back runs again, and a retry whose effect the state still holds does not. newTestWorld sets
// environment variables, so the cases run serially.
func TestIdempotent_MemoryRewindsWithTheWorldState(t *testing.T) {
	t.Run("in-process restore to before admission", func(t *testing.T) {
		var clk rewindClock

		w, eff := newRewindWorld(t)
		w.Tick(clk.next()) // h0: snapshot of the empty world
		sendRewind(t, w, 2)
		w.Tick(clk.next()) // h1: applied, not snapshotted
		require.Equal(t, 1, countRewind(eff, 2))

		w.reset()
		require.NoError(t, w.restore(context.Background()))
		require.Equal(t, 0, countRewind(eff, 2), "the restore rolled the effect back")

		sendRewind(t, w, 2)
		w.Tick(clk.next())
		assert.Equal(t, 1, countRewind(eff, 2), "the rolled-back command's retry runs")
	})

	t.Run("in-process restore to after admission", func(t *testing.T) {
		var clk rewindClock

		w, eff := newRewindWorld(t)
		sendRewind(t, w, 3)
		w.Tick(clk.next()) // h0: applied and snapshotted
		w.Tick(clk.next())

		w.reset()
		require.NoError(t, w.restore(context.Background()))
		require.Equal(t, 1, countRewind(eff, 3), "the restored state holds the effect")

		sendRewind(t, w, 3)
		w.Tick(clk.next())
		assert.Equal(t, 1, countRewind(eff, 3), "the retry is not applied a second time")
	})

	t.Run("restart from a snapshot that holds the effect", func(t *testing.T) {
		var clk rewindClock

		w, _ := newRewindWorld(t)
		sendRewind(t, w, 1)
		w.Tick(clk.next()) // h0: applied and snapshotted

		r, eff := restartRewindWorld(t, w)
		require.Equal(t, 1, countRewind(eff, 1), "the restored snapshot holds the effect")

		sendRewind(t, r, 1)
		r.Tick(clk.next())
		assert.Equal(t, 1, countRewind(eff, 1), "the retry is not applied a second time")
	})

	t.Run("restart from a snapshot before admission", func(t *testing.T) {
		var clk rewindClock

		w, _ := newRewindWorld(t)
		w.Tick(clk.next()) // h0: snapshot of the empty world
		sendRewind(t, w, 1)
		w.Tick(clk.next()) // h1: applied, not snapshotted

		r, eff := restartRewindWorld(t, w)
		require.Equal(t, 0, countRewind(eff, 1))

		sendRewind(t, r, 1)
		r.Tick(clk.next())
		assert.Equal(t, 1, countRewind(eff, 1), "the retry is applied once")
	})

	t.Run("debug reset", func(t *testing.T) {
		var clk rewindClock

		w, eff := newRewindWorld(t)
		sendRewind(t, w, 1)
		w.Tick(clk.next())
		require.Equal(t, 1, countRewind(eff, 1))

		w.reset()
		require.Equal(t, 0, countRewind(eff, 1))

		sendRewind(t, w, 1)
		w.Tick(clk.next())
		assert.Equal(t, 1, countRewind(eff, 1), "a reset world judges the ID afresh")
	})
}

// The memory survives the snapshot encoding unchanged, in an order independent of map iteration.
func TestIdempotent_MemorySnapshotRoundTrip(t *testing.T) {
	t.Parallel()

	at := time.Unix(1_000_000, 0).UTC()
	m := commandMemory{
		"bob":   {{command: "cast", id: 9, at: at, verdict: ShardOnly}},
		"alice": {{command: "cast", id: 1, at: at}, {command: "move", id: 1, at: at.Add(time.Second)}},
	}

	pb := m.toProto()
	require.Len(t, pb, 3)
	assert.Equal(t, []string{"alice", "alice", "bob"},
		[]string{pb[0].GetPlayerId(), pb[1].GetPlayerId(), pb[2].GetPlayerId()}, "players ascend")
	assert.Equal(t, m, commandMemoryFromProto(pb))
	assert.Nil(t, commandMemory{}.toProto(), "an empty memory adds nothing to a snapshot")
}
