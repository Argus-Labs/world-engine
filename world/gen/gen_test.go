package gen_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/gen"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/session"
)

type vec2 struct {
	X float32
	Y float32
}

type samplePlayer struct {
	Name   string
	Pos    vec2
	Score  int64
	Flags  [2]uint8
	Tags   []string
	Bag    map[string]int32
	Raw    []byte
	Active bool
}

type moveCmd struct {
	Target world.ID
	Dir    vec2
}

type hitEvent struct {
	Victim world.ID
	Damage int32
}

type sampleGame struct {
	Players world.SyncMap[world.ID, samplePlayer]
	Round   world.SyncVar[uint32]
	Cursors world.SyncPlayer[session.InputCursor]
	Move    world.Command[moveCmd]
	Hit     world.Event[hitEvent]
}

func newSampleGame(reg *world.Registry) *sampleGame {
	return &sampleGame{
		Players: world.NewSyncMap[world.ID, samplePlayer](reg, "game.Player"),
		Round:   world.NewSyncVar[uint32](reg, "game.Round"),
		Cursors: session.NewInputCursors(reg),
		Move:    world.NewCommand[moveCmd](reg, "game.Move"),
		Hit:     world.NewEvent[hitEvent](reg, "game.Hit"),
	}
}

func (g *sampleGame) Update(*world.Context) {}

func TestGenerateTypeScriptAndCSharp(t *testing.T) {
	t.Parallel()

	w, err := world.New(world.MakeFactory(newSampleGame))
	require.NoError(t, err)

	defer func() { _ = w.Close() }()

	tsBytes, err := gen.GenerateTypeScript(w.Schema())
	require.NoError(t, err)

	ts := string(tsBytes)
	assert.Contains(t, ts, `from "@argus-labs/world"`)
	assert.Contains(t, ts, "export interface Vec2")
	assert.Contains(t, ts, "export interface GamePlayer")
	assert.Contains(t, ts, "score: bigint;")
	assert.Contains(t, ts, "target: bigint;")
	assert.Contains(t, ts, "r.readInt64()")
	assert.Contains(t, ts, "r.readUint64()")
	assert.Contains(t, ts, "gamePlayer: s.map<bigint, GamePlayer>")
	assert.Contains(t, ts, "gameRound: s.var<number>")
	assert.Contains(t, ts, "sessionInputCursor: s.playerVar<SessionInputCursor>")
	assert.Contains(t, ts, "gameMove: s.command<GameMove>")
	assert.Contains(t, ts, "gameHit: s.event<GameHit>")

	csBytes, err := gen.GenerateCSharp(w.Schema(), gen.CSharpOptions{Namespace: "MyGame", ClassName: "Demo"})
	require.NoError(t, err)

	cs := string(csBytes)
	assert.Contains(t, cs, "namespace MyGame")
	assert.Contains(t, cs, "public readonly struct Vec2")
	assert.Contains(t, cs, "public readonly struct GamePlayer")
	assert.Contains(t, cs, "public WorldList<string> Tags { get; }")
	assert.Contains(t, cs, "public WorldMap<string, int> Bag { get; }")
	assert.Contains(t, cs, "public static class DemoWire")
	assert.Contains(t, cs, "public static class DemoSchema")
	assert.Contains(t, cs, "public sealed class DemoClient")
	assert.Contains(t, cs, "SyncPlayer<SessionInputCursor> SessionInputCursor")
}

func TestSyncSchemaEvolutionAndCheck(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "schema.json")

	w1, err := world.New(world.MakeFactory(newSampleGame))
	require.NoError(t, err)

	defer func() { _ = w1.Close() }()

	// Check mode fails when missing.
	_, _, err = gen.SyncSchema(schemaPath, w1.Schema(), false, true)
	require.ErrorIs(t, err, gen.ErrSchemaDrift)

	// Write initial schema.json.
	s1, changed, err := gen.SyncSchema(schemaPath, w1.Schema(), false, false)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, uint64(1), s1.SchemaRevision)

	// Re-sync in check mode succeeds when unchanged.
	_, changed, err = gen.SyncSchema(schemaPath, w1.Schema(), false, true)
	require.NoError(t, err)
	assert.False(t, changed)

	// Append-only change bumps revision and preserves prev hash.
	s2Raw := *w1.Schema()
	s2Raw.Types = append(append([]msgpack.TypeDef(nil), w1.Schema().Types...), msgpack.TypeDef{
		Name:      "game.Bonus",
		TypeID:    msgpack.TypeID("game.Bonus"),
		Kind:      msgpack.KindSyncVar,
		ValueType: msgpack.TypeRef{Kind: "u32"},
	})
	s2Raw.SchemaHash = "new-append-only-hash"

	s2, changed, err := gen.SyncSchema(schemaPath, &s2Raw, false, false)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, uint64(2), s2.SchemaRevision)
	assert.Equal(t, []string{s1.SchemaHash}, s2.AcceptedHashes)

	// Breaking removal fails unless --breaking is set.
	s3Broken := *w1.Schema()
	s3Broken.Types = nil
	s3Broken.SchemaHash = "broken-hash"

	_, _, err = gen.SyncSchema(schemaPath, &s3Broken, false, false)
	require.ErrorIs(t, err, msgpack.ErrBreakingSchema)

	s3, changed, err := gen.SyncSchema(schemaPath, &s3Broken, true, false)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, uint64(3), s3.SchemaRevision)
	assert.Empty(t, s3.AcceptedHashes)
}
