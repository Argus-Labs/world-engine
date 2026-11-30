package cardinal

import (
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

type catalogSample struct {
	Renamed  int    `msgpack:"wire" json:"other"`
	Skipped  int    `msgpack:"-"    json:"visible"`
	Default  string `               json:"not_default"`
	Grid     [2][3]int
	Nested   immutable.Slice[immutable.Slice[[2]int]]
	Objects  []map[string]*catalogSample
	Bytes    [2]byte
	ByteList immutable.Slice[byte]
	Counts   map[uint64]int8
}

func (catalogSample) Name() string { return "sample" }

type catalogNamed string

func (n catalogNamed) Name() string { return string(n) }

type catalogMapped struct {
	ByName immutable.Map[string, immutable.Slice[int]]
	ByID   immutable.Map[uint16, bool]
}

func (catalogMapped) Name() string { return "mapped" }

func TestCatalogDescribesImmutableMap(t *testing.T) {
	t.Parallel()

	c := newIntrospectCatalog()
	require.NoError(t, c.register(introspectCommand, catalogMapped{}.Name(), catalogMapped{}))
	require.NoError(t, c.finalize())
	root := c.commands()[0].GetJsonSchema().AsMap()
	properties := resolveSchemaRef(t, root, root)["properties"].(map[string]any)

	byName := properties["ByName"].(map[string]any)
	assert.Equal(t, "object", byName["type"])
	assert.NotContains(t, byName, "x-msgpack-key-format")
	assert.Equal(t, "array", byName["additionalProperties"].(map[string]any)["type"])

	byID := properties["ByID"].(map[string]any)
	assert.Equal(t, "object", byID["type"])
	assert.Equal(t, "uint16", byID["x-msgpack-key-format"])
	assert.Equal(t, "boolean", byID["additionalProperties"].(map[string]any)["type"])
}

func TestCatalogLifecycle(t *testing.T) {
	t.Parallel()

	c := newIntrospectCatalog()
	for _, kind := range []introspectKind{introspectCommand, introspectComponent, introspectEvent} {
		require.NoError(t, c.register(kind, "z", catalogNamed("z")))
		require.NoError(t, c.register(kind, "a", catalogNamed("a")))
		require.NoError(t, c.register(kind, "a", catalogNamed("a")))
	}

	require.NoError(t, c.finalize())
	require.NoError(t, c.finalize())
	require.ErrorContains(t, c.register(introspectCommand, catalogSample{}.Name(), catalogSample{}), "finalized")

	for _, types := range [][]string{
		{c.commands()[0].GetName(), c.commands()[1].GetName()},
		{c.components()[0].GetName(), c.components()[1].GetName()},
		{c.events()[0].GetName(), c.events()[1].GetName()},
	} {
		assert.Equal(t, []string{"a", "z"}, types)
	}

	assert.Equal(t, "string", c.commands()[0].GetJsonSchema().AsMap()["type"])
}

func resolveSchemaRef(t *testing.T, root, node map[string]any) map[string]any {
	t.Helper()

	if ref, ok := node["$ref"].(string); ok {
		return root["$defs"].(map[string]any)[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
	}

	return node
}

func TestCatalogMatchesMessagePack(t *testing.T) {
	t.Parallel()

	v := catalogSample{
		Renamed: 7, Skipped: 99, Default: "text", Grid: [2][3]int{{1, 2, 3}, {4, 5, 6}},
		Nested: immutable.SliceOf(immutable.SliceOf([2]int{8, 9})),
		Bytes:  [2]byte{1, 2}, ByteList: immutable.SliceOf(byte(3), byte(4)),
		Objects: []map[string]*catalogSample{{"child": {Renamed: 10}, "absent": nil}},
	}
	c := newIntrospectCatalog()
	require.NoError(t, c.register(introspectCommand, v.Name(), v))
	require.NoError(t, c.finalize())
	root := c.commands()[0].GetJsonSchema().AsMap()
	properties := resolveSchemaRef(t, root, root)["properties"].(map[string]any)
	data, err := serializeValue(v)
	require.NoError(t, err)

	var wire map[string]any
	require.NoError(t, msgpack.Unmarshal(data, &wire))
	assert.Len(t, properties, len(wire))

	for key := range wire {
		assert.Contains(t, properties, key)
	}

	assert.Contains(t, properties, "wire")
	assert.NotContains(t, properties, "other")
	assert.NotContains(t, properties, "Skipped")
	assert.Contains(t, properties, "Default")
	assert.Equal(t, false, resolveSchemaRef(t, root, root)["additionalProperties"])

	counts := properties["Counts"].(map[string]any)["anyOf"].([]any)[0].(map[string]any)
	assert.Equal(t, "uint64", counts["x-msgpack-key-format"])
	assert.Equal(t, "int8", counts["additionalProperties"].(map[string]any)["format"])

	grid := properties["Grid"].(map[string]any)
	assert.InDelta(t, 2, grid["minItems"], 0)
	assert.InDelta(t, 2, grid["maxItems"], 0)
	row := grid["items"].(map[string]any)
	assert.InDelta(t, 3, row["minItems"], 0)
	assert.Len(t, wire["Grid"], 2)
	assert.Len(t, wire["Grid"].([]any)[0], 3)

	nested := properties["Nested"].(map[string]any)
	for range 2 {
		assert.Equal(t, "array", nested["type"])
		nested = nested["items"].(map[string]any)
	}

	assert.InDelta(t, 2, nested["maxItems"], 0)
	assert.Equal(t, []any{[]any{[]any{int8(8), int8(9)}}}, wire["Nested"])
	assert.Equal(t, []byte{1, 2}, wire["Bytes"])
	assert.Equal(t, "base64", properties["Bytes"].(map[string]any)["contentEncoding"])
	assert.Equal(t, []any{uint8(3), uint8(4)}, wire["ByteList"])
	assert.Equal(t, "array", properties["ByteList"].(map[string]any)["type"])
	objects := properties["Objects"].(map[string]any)["anyOf"].([]any)[0].(map[string]any)
	assert.Equal(t, "array", objects["type"])
	objectMap := objects["items"].(map[string]any)["anyOf"].([]any)[0].(map[string]any)
	assert.Equal(t, "object", objectMap["type"])
	pointer := objectMap["additionalProperties"].(map[string]any)["anyOf"].([]any)
	assert.Equal(t, resolveSchemaRef(t, root, root), resolveSchemaRef(t, root, pointer[0].(map[string]any)))
	assert.Equal(t, "null", pointer[1].(map[string]any)["type"])

	children := wire["Objects"].([]any)[0].(map[string]any)
	assert.Nil(t, children["absent"])
	assert.Equal(t, int8(10), children["child"].(map[string]any)["wire"])
}

type catalogTimestamped struct {
	At time.Time
}

func (catalogTimestamped) Name() string { return "timestamped" }

func TestCatalogDescribesTimestampAsString(t *testing.T) {
	t.Parallel()

	c := newIntrospectCatalog()
	require.NoError(t, c.register(introspectCommand, catalogTimestamped{}.Name(), catalogTimestamped{}))
	require.NoError(t, c.finalize())
	root := c.commands()[0].GetJsonSchema().AsMap()
	properties := resolveSchemaRef(t, root, root)["properties"].(map[string]any)
	assert.Equal(t, map[string]any{"type": "string", "format": "date-time"}, properties["At"])
}

type catalogEmbedded struct {
	Value int `msgpack:"value" json:"wrong"`
}

type catalogEmbeddedRenamed struct {
	catalogEmbedded `msgpack:"ignored_name"`
}

func (catalogEmbeddedRenamed) Name() string { return "embedded" }

type catalogEmbeddedNoInline struct {
	catalogEmbedded `msgpack:"nested,noinline"`
}

func (catalogEmbeddedNoInline) Name() string { return "noinline" }

type catalogEmbeddedConflict struct {
	Value int `msgpack:"value"`
	//nolint:embeddedstructfieldcheck // Field order exercises codec conflict handling.
	catalogEmbedded
}

func (catalogEmbeddedConflict) Name() string { return "conflict" }

func TestCatalogEmbeddingMatchesMessagePack(t *testing.T) {
	t.Parallel()

	for _, value := range []Named{
		catalogEmbeddedRenamed{catalogEmbedded{Value: 1}},
		catalogEmbeddedNoInline{catalogEmbedded{Value: 2}},
		catalogEmbeddedConflict{Value: 3, catalogEmbedded: catalogEmbedded{Value: 4}},
	} {
		t.Run(value.Name(), func(t *testing.T) {
			t.Parallel()

			c := newIntrospectCatalog()
			require.NoError(t, c.register(introspectCommand, value.Name(), value))
			require.NoError(t, c.finalize())
			root := c.commands()[0].GetJsonSchema().AsMap()
			properties := resolveSchemaRef(t, root, root)["properties"].(map[string]any)
			data, err := serializeValue(value)
			require.NoError(t, err)

			var wire map[string]any
			require.NoError(t, msgpack.Unmarshal(data, &wire))
			assert.Len(t, properties, len(wire))

			for key := range wire {
				assert.Contains(t, properties, key)
			}
		})
	}
}

type catalogAddressed struct {
	IP netip.Addr
}

func (catalogAddressed) Name() string { return "addressed" }

func TestCatalogDescribesAddrAsString(t *testing.T) {
	t.Parallel()

	c := newIntrospectCatalog()
	require.NoError(t, c.register(introspectCommand, catalogAddressed{}.Name(), catalogAddressed{}))
	require.NoError(t, c.finalize())
	root := c.commands()[0].GetJsonSchema().AsMap()
	properties := resolveSchemaRef(t, root, root)["properties"].(map[string]any)
	assert.Equal(t, map[string]any{"type": "string", "format": "ip"}, properties["IP"])
}
