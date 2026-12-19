package shardclient_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"

	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest/testgame"
)

// arenaLock is a lock with every shape of field a schema can hold.
const arenaLock = `version 3
epoch 3

command arena.Build = 1 {
  Name string = 1
  Count sint64 = 2
  Big uint64 = 3
  Small sint32 = 4
  Ratio double = 5
  On bool = 6
  Raw bytes = 7
  Key bytes<4> = 8
  Target entity = 9
  Amount fixed = 10
  Tags list<string> = 11
  Grid list<list<sint32>> = 12
  Stock map<string,uint32> = 13
  Slots map<sint32,arena.Slot> = 14
  Corner arena.Point = 15
  Path array<2,arena.Point> = 16
}

struct arena.Point {
  X sint32 = 1
  Y sint32 = 2
}

struct arena.Slot {
  Item string = 1
  Next list<arena.Slot> = 2
}

command lobby.Build = 2 {
  Room string = 1
}

command lobby.Leave = 3 {
}

table lobby.Seat = 4 {
  Taken bool = 1
}
`

func arena(t *testing.T) *shardclient.Schema {
	t.Helper()

	schema, err := shardclient.ParseSchema(arenaLock)
	require.NoError(t, err)

	return schema
}

func TestParseSchemaRefusesWhatIsNotALock(t *testing.T) {
	t.Parallel()

	_, err := shardclient.ParseSchema("not a lock")
	require.ErrorIs(t, err, wire.ErrLockSyntax)
}

func TestInspectAndStateNames(t *testing.T) {
	t.Parallel()

	schema := arena(t)
	want, err := schema.JSONSchema("lobby.Seat")
	require.NoError(t, err)
	got, err := schema.JSONSchema("Seat")
	require.NoError(t, err)
	assert.Equal(t, want, got)

	_, err = schema.JSONSchema("Build")
	require.ErrorIs(t, err, shardclient.ErrUnknownType)
	require.ErrorContains(t, err, "arena.Build, lobby.Build")

	name, err := schema.ResolveState("Seat")
	require.NoError(t, err)
	assert.Equal(t, "lobby.Seat", name)

	_, err = schema.ResolveState("Leave")
	require.ErrorContains(t, err, "no state type")
	require.ErrorContains(t, err, "lobby.Seat")

	ambiguous, err := shardclient.ParseSchema(arenaLock + "table arena.Seat = 5 {\n}\n")
	require.NoError(t, err)
	_, err = ambiguous.ResolveState("Seat")
	require.ErrorIs(t, err, shardclient.ErrUnknownType)
	require.ErrorContains(t, err, "arena.Seat")
	require.ErrorContains(t, err, "lobby.Seat")
}

func TestSchemaResolve(t *testing.T) {
	t.Parallel()

	schema := arena(t)

	assert.Equal(t, []string{"arena.Build", "lobby.Build", "lobby.Leave"}, schema.Names(wire.KindCommand))
	assert.Equal(t, []string{"lobby.Seat"}, schema.Names(wire.KindTable))
	assert.Empty(t, schema.Names(wire.KindEvent))

	name, err := schema.Resolve(wire.KindCommand, "lobby.Build")
	require.NoError(t, err)
	assert.Equal(t, "lobby.Build", name)

	// A bare name stands for the one command that has it.
	name, err = schema.Resolve(wire.KindCommand, "Leave")
	require.NoError(t, err)
	assert.Equal(t, "lobby.Leave", name)

	_, err = schema.Resolve(wire.KindCommand, "Build")
	require.ErrorIs(t, err, shardclient.ErrUnknownType)
	require.ErrorContains(t, err, "arena.Build, lobby.Build")

	_, err = schema.Resolve(wire.KindCommand, "Jump")
	require.ErrorIs(t, err, shardclient.ErrUnknownType)
	require.ErrorContains(t, err, "the shard has: arena.Build, lobby.Build, lobby.Leave")

	// A type of another kind is not a command.
	_, err = schema.Resolve(wire.KindCommand, "lobby.Seat")
	require.ErrorIs(t, err, shardclient.ErrUnknownType)

	typ, ok := schema.Type("lobby.Leave")
	require.True(t, ok)
	assert.Equal(t, uint32(3), typ.ID)
}

// TestSchemaEncodeThenDecode: every shape of field survives from JSON to the wire and back, a
// 64-bit integer given as a number or as a string, and a collection held in a collection.
func TestSchemaEncodeThenDecode(t *testing.T) {
	t.Parallel()

	schema := arena(t)

	payload, err := schema.Encode("arena.Build", []byte(`{
		"Name": "tower",
		"Count": "-9007199254740993",
		"Big": 18446744073709551615,
		"Small": -7,
		"Ratio": 0.25,
		"On": true,
		"Raw": "AQID",
		"Key": "3q2+7w==",
		"Target": "4294967298",
		"Amount": "-65536",
		"Tags": ["a", "b"],
		"Grid": [{"Items": [1, 2]}, {"Items": []}, {"Items": [3]}],
		"Stock": {"wood": 3, "iron": 1},
		"Slots": {"2": {"Item": "axe", "Next": [{"Item": "pick"}]}},
		"Corner": {"X": 1, "Y": -1},
		"Path": [{"X": 1}, {"Y": 2}]
	}`))
	require.NoError(t, err)

	got, err := schema.Decode("arena.Build", payload)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{
		"Name":   "tower",
		"Count":  int64(-9007199254740993),
		"Big":    uint64(math.MaxUint64),
		"Small":  int32(-7),
		"Ratio":  0.25,
		"On":     true,
		"Raw":    []byte{1, 2, 3},
		"Key":    []byte{0xde, 0xad, 0xbe, 0xef},
		"Target": uint64(4294967298),
		"Amount": int64(-65536),
		"Tags":   []any{"a", "b"},
		"Grid":   []any{[]any{int32(1), int32(2)}, []any{}, []any{int32(3)}},
		"Stock":  map[any]any{"wood": uint32(3), "iron": uint32(1)},
		"Slots": map[any]any{2: map[string]any{
			"Item": "axe", "Next": []any{map[string]any{"Item": "pick", "Next": []any{}}},
		}},
		"Corner": map[string]any{"X": int32(1), "Y": int32(-1)},
		"Path":   []any{map[string]any{"X": int32(1), "Y": int32(0)}, map[string]any{"X": int32(0), "Y": int32(2)}},
	}, got)

	// A field left out is zero, and is still there when read back.
	empty, err := schema.Encode("arena.Build", []byte(`{}`))
	require.NoError(t, err)
	assert.Empty(t, empty, "zero-valued fields are not written")

	zero, err := schema.Decode("arena.Build", empty)
	require.NoError(t, err)
	assert.Len(t, zero, 16)
	assert.Empty(t, zero["Name"])
	assert.Equal(t, int64(0), zero["Count"])
	assert.Equal(t, []any{}, zero["Tags"])
	assert.Equal(t, map[any]any{}, zero["Stock"])
}

func TestSchemaEncodeRefusesWhatTheTypeIsNot(t *testing.T) {
	t.Parallel()

	schema := arena(t)

	tests := []struct {
		name, typ, value, want string
	}{
		{"a field the type does not have", "lobby.Build", `{"Rooom": "a"}`, "Rooom"},
		{"a value of the wrong type", "lobby.Build", `{"Room": 3}`, "the JSON is not a lobby.Build"},
		{"not JSON", "lobby.Build", `{`, "the JSON is not a lobby.Build"},
		{"a number too large for the field", "arena.Build", `{"Small": 4294967296}`, "the JSON is not a arena.Build"},
		{"a type the shard does not have", "lobby.Jump", `{}`, `"lobby.Jump"`},
		{"a wrapper is not a type", "Build_GridItem", `{}`, `"Build_GridItem"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := schema.Encode(tt.typ, []byte(tt.value))
			require.ErrorContains(t, err, tt.want)
		})
	}

	_, err := schema.Decode("lobby.Build", []byte{0xff})
	require.ErrorContains(t, err, "the payload is not a lobby.Build")

	_, err = schema.Decode("lobby.Jump", nil)
	require.ErrorIs(t, err, shardclient.ErrUnknownType)
}

func TestSchemaJSONSchema(t *testing.T) {
	t.Parallel()

	schema := arena(t)

	got, err := schema.JSONSchema("arena.Build")
	require.NoError(t, err)

	// Through JSON, as a tool's caller reads it.
	text, err := json.Marshal(got)
	require.NoError(t, err)

	point := `{"type":"object","additionalProperties":false,"x-field-order":["X","Y"],"properties":{
		"X":{"type":"integer","format":"int32"},"Y":{"type":"integer","format":"int32"}}}`

	assert.JSONEq(t, `{
		"type": "object",
		"additionalProperties": false,
		"x-field-order": ["Name", "Count", "Big", "Small", "Ratio", "On", "Raw", "Key", "Target", "Amount", "Tags",
			"Grid", "Stock", "Slots", "Corner", "Path"],
		"properties": {
			"Name": {"type": "string"},
			"Count": {"type": ["string", "integer"], "format": "int64"},
			"Big": {"type": ["string", "integer"], "format": "uint64"},
			"Small": {"type": "integer", "format": "int32"},
			"Ratio": {"type": "number"},
			"On": {"type": "boolean"},
			"Raw": {"type": "string", "contentEncoding": "base64"},
			"Key": {"type": "string", "contentEncoding": "base64"},
			"Target": {"type": ["string", "integer"], "format": "uint64"},
			"Amount": {"type": ["string", "integer"], "format": "int64"},
			"Tags": {"type": "array", "items": {"type": "string"}},
			"Grid": {"type": "array", "items": {
				"type": "object", "additionalProperties": false, "x-field-order": ["Items"],
				"properties": {"Items": {"type": "array", "items": {"type": "integer", "format": "int32"}}}
			}},
			"Stock": {
				"type": "object", "additionalProperties": {"type": "integer", "format": "uint32"},
				"description": "a map: an object whose keys are the map's keys, written as strings"
			},
			"Slots": {
				"type": "object", "additionalProperties": {"$ref": "#/$defs/arena.Slot"},
				"description": "a map: an object whose keys are the map's keys, written as strings"
			},
			"Corner": {"$ref": "#/$defs/arena.Point"},
			"Path": {"type": "array", "items": {"$ref": "#/$defs/arena.Point"}}
		},
		"$defs": {
			"arena.Point": `+point+`,
			"arena.Slot": {
				"type": "object", "additionalProperties": false, "x-field-order": ["Item", "Next"],
				"properties": {
					"Item": {"type": "string"},
					"Next": {"type": "array", "items": {"$ref": "#/$defs/arena.Slot"}}
				}
			}
		}
	}`, string(text))

	// A type that holds no struct has no definitions.
	leave, err := schema.JSONSchema("lobby.Leave")
	require.NoError(t, err)
	assert.NotContains(t, leave, "$defs")
	assert.Empty(t, leave["properties"])

	_, err = schema.JSONSchema("lobby.Jump")
	require.ErrorIs(t, err, shardclient.ErrUnknownType)
}

// TestSchemaEncodesWhatTheGamesCodecDoes: the payload built from JSON and the lock alone is,
// byte for byte, the one the game's generated codec writes, and the codec reads it back.
func TestSchemaEncodesWhatTheGamesCodecDoes(t *testing.T) {
	t.Parallel()

	schema, err := shardclient.ParseSchema(testgame.WireLock())
	require.NoError(t, err)

	w, err := world.New(world.MakeFactory(testgame.New))
	require.NoError(t, err)

	catalog, err := testgame.WireCatalog(w.Schema())
	require.NoError(t, err)

	attacks, err := wire.CodecFor[testgame.AttackPlayer](catalog)
	require.NoError(t, err)

	want := testgame.AttackPlayer{Target: "default-3", Damage: 30}

	payload, err := schema.Encode("game.AttackPlayer", []byte(`{"Target": "default-3", "Damage": 30}`))
	require.NoError(t, err)
	assert.Equal(t, attacks.Append(nil, &want), payload)

	var got testgame.AttackPlayer
	require.NoError(t, attacks.Decode(payload, &got))
	assert.Equal(t, want, got)

	// A 64-bit field, which state shows as a string: Gravestone.DiedAt.
	graves, err := wire.CodecFor[testgame.Gravestone](catalog)
	require.NoError(t, err)

	stone := testgame.Gravestone{Nickname: "ada", DiedAt: 1 << 40}

	payload, err = schema.Encode("game.Gravestone", []byte(`{"Nickname": "ada", "DiedAt": "1099511627776"}`))
	require.NoError(t, err)
	assert.Equal(t, graves.Append(nil, &stone), payload)

	decoded, err := schema.Decode("game.Gravestone", payload)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"Nickname": "ada", "DiedAt": uint64(1 << 40)}, decoded)

	// A signed field, which the wire writes zigzag: Health.HP.
	health, err := wire.CodecFor[testgame.Health](catalog)
	require.NoError(t, err)

	hurt := testgame.Health{HP: -3}

	payload, err = schema.Encode("game.Health", []byte(`{"HP": -3}`))
	require.NoError(t, err)
	assert.Equal(t, health.Append(nil, &hurt), payload)
}
