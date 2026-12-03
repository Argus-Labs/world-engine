package cardinal

import (
	"bytes"
	"math"
	"testing"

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
