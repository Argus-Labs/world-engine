package wiregen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
)

const (
	sessionPkg    = "github.com/argus-labs/world-engine/world/session"
	intershardPkg = "github.com/argus-labs/world-engine/world/intershard"
)

type frameworkMove struct {
	DX int32
	DY int32
}

type frameworkScore struct {
	Points int64
}

type frameworkDummyGame struct{}

func (*frameworkDummyGame) Update(*world.Context) {}

// TestFrameworkConstructorsMatchReflect verifies that static wiregen scanning of session,
// intershard, and physics framework constructors matches runtime wire.Reflect byte-for-byte.
func TestFrameworkConstructorsMatchReflect(t *testing.T) {
	t.Parallel()

	t.Run("session.NewSignals", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package signalsonly

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

type Game struct{ Signals session.Signals }
func (*Game) Update(*world.Context) {}

//world:game
func NewGame(reg *world.Registry) *Game {
	return &Game{Signals: session.NewSignals(reg)}
}
`)

		fromSource := static(t, pat)
		running := reflected(t, func(reg *world.Registry) world.Game {
			_ = session.NewSignals(reg)
			return &frameworkDummyGame{}
		})

		require.Equal(t, running, fromSource)
		assert.Empty(t, wire.Check(fromSource, wire.NewLock(running)))

		res, err := wiregen.Generate(wiregen.Options{Patterns: []string{pat}})
		require.NoError(t, err)
		require.NoError(t, res.Write())

		require.Len(t, res.Foreign, 1)
		assert.Equal(t, sessionPkg, res.Foreign[0].Path)
		assert.Equal(t, []string{"session.Connected", "session.Disconnected"}, registered(res.Foreign[0].Decls))
	})

	t.Run("session.NewRoster and session.NewPlayerCommand", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package rostergame

import (
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

type Move struct {
	DX int32
	DY int32
}

type Game struct {
	Roster *session.Roster
	Moves  session.PlayerCommand[Move]
}

func (*Game) Update(*world.Context) {}

//world:game
func NewGame(reg *world.Registry) *Game {
	roster := session.NewRoster(reg, session.WithGrace(5*time.Second))
	return &Game{
		Roster: roster,
		Moves:  session.NewPlayerCommand[Move](reg, roster, "game.Move"),
	}
}
`)

		fromSource := static(t, pat)
		running := reflected(t, func(reg *world.Registry) world.Game {
			roster := session.NewRoster(reg, session.WithGrace(5*time.Second))
			_ = session.NewPlayerCommand[frameworkMove](reg, roster, "game.Move")

			return &frameworkDummyGame{}
		})

		require.Equal(t, running, fromSource)
		assert.Empty(t, wire.Check(fromSource, wire.NewLock(running)))
	})

	t.Run("intershard.NewState", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package iscgame

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
)

type Game struct{ ISC *intershard.State }
func (*Game) Update(*world.Context) {}

//world:game
func NewGame(reg *world.Registry) *Game {
	return &Game{ISC: intershard.NewState(reg)}
}
`)

		fromSource := static(t, pat)
		running := reflected(t, func(reg *world.Registry) world.Game {
			_ = intershard.NewState(reg)
			return &frameworkDummyGame{}
		})

		require.Equal(t, running, fromSource)
		assert.Empty(t, wire.Check(fromSource, wire.NewLock(running)))
	})

	t.Run("combined session, intershard, and physics shard", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package fullshard

import (
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/session"
)

type move struct {
	DX int32
	DY int32
}

type Score struct {
	Points int64
}

type Game struct {
	Roster  *session.Roster
	Moves   session.PlayerCommand[move]
	ISC     *intershard.State
	Physics *physics.Space
	Scores  world.Table[Score]
}

func (g *Game) Update(ctx *world.Context) {
	g.Roster.Process(ctx)
	g.ISC.Process(ctx)
	_ = g.Physics.Step(ctx)
}

//world:game
func NewGame(reg *world.Registry) *Game {
	roster := session.NewRoster(reg, session.WithGrace(5*time.Second))
	return &Game{
		Roster:  roster,
		Moves:   session.NewPlayerCommand[move](reg, roster, "fullshard.Move"),
		ISC:     intershard.NewState(reg),
		Physics: physics.NewSpace(reg, physics.WithPublicMotion()),
		Scores:  world.NewTable[Score](reg, "fullshard.Score", world.Public),
	}
}
`)

		fromSource := static(t, pat)
		running := reflected(t, func(reg *world.Registry) world.Game {
			roster := session.NewRoster(reg, session.WithGrace(5*time.Second))
			_ = session.NewPlayerCommand[frameworkMove](reg, roster, "fullshard.Move")
			_ = intershard.NewState(reg)
			_ = physics.NewSpace(reg, physics.WithPublicMotion())
			_ = world.NewTable[frameworkScore](reg, "fullshard.Score", world.Public)

			return &frameworkDummyGame{}
		})

		require.Equal(t, running, fromSource)
		assert.Empty(t, wire.Check(fromSource, wire.NewLock(running)))
	})
}

// TestGenerateFrameworkShardEndToEnd scans, generates, compiles, and runs a complete shard using
// session.NewRoster, session.NewPlayerCommand, intershard.NewState, physics.NewSpace, and
// //world:game Definition(...) calling server.Define.
func TestGenerateFrameworkShardEndToEnd(t *testing.T) {
	t.Parallel()

	//nolint:usetesting // must stay inside the Go module so packages.Load and go test resolve world imports
	dir, err := os.MkdirTemp("testdata", "run-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })

	gameSrc := `package fullshard

import (
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/session"
)

type steer struct {
	DX int32
	DY int32
}

type Score struct {
	Points int64
}

type Game struct {
	Roster  *session.Roster
	Steers  session.PlayerCommand[steer]
	ISC     *intershard.State
	Physics *physics.Space
	Scores  world.Table[Score]
}

func (g *Game) Update(ctx *world.Context) {
	g.Roster.Process(ctx)
	g.ISC.Process(ctx)
	for entity, cmd := range g.Steers.All(ctx) {
		g.Scores.Set(entity, Score{Points: int64(cmd.Body.DX + cmd.Body.DY)})
	}
	_ = g.Physics.Step(ctx)
}

//world:game
func NewGame(reg *world.Registry) *Game {
	roster := session.NewRoster(reg, session.WithGrace(3*time.Second))
	return &Game{
		Roster:  roster,
		Steers:  session.NewPlayerCommand[steer](reg, roster, "fullshard.Steer"),
		ISC:     intershard.NewState(reg),
		Physics: physics.NewSpace(reg, physics.WithPublicMotion()),
		Scores:  world.NewTable[Score](reg, "fullshard.Score", world.Public),
	}
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "game.go"), []byte(gameSrc), 0o600))

	pat := "./" + filepath.ToSlash(dir)
	res, err := wiregen.Generate(wiregen.Options{Patterns: []string{pat}})
	require.NoError(t, err)
	require.NoError(t, res.Write())

	// Second run is clean (0 stale, 0 findings).
	again, err := wiregen.Generate(wiregen.Options{Patterns: []string{pat}})
	require.NoError(t, err)
	assert.Empty(t, again.Findings)
	assert.Empty(t, again.Stale())

	// Verify foreign packages were discovered without writing generated files into them.
	foreignPaths := make([]string, 0, len(res.Foreign))
	for _, pkg := range res.Foreign {
		foreignPaths = append(foreignPaths, pkg.Path)
		assert.NoFileExists(t, filepath.Join(pkg.Dir, wiregen.GenFileName))
		assert.NoFileExists(t, filepath.Join(pkg.Dir, wire.LockFileName))
	}

	assert.Equal(t, []string{intershardPkg, physicsPkg, sessionPkg}, foreignPaths)

	genBytes, err := os.ReadFile(filepath.Join(dir, wiregen.GenFileName))
	require.NoError(t, err)

	genCode := string(genBytes)
	assert.Contains(t, genCode, "func Definition(configure ...func(*server.Options)) world.Definition {")
	assert.Contains(
		t,
		genCode,
		"return server.Define(world.MakeFactory(NewGame), WireLock(), WireCodecs(), configure...)",
	)
	assert.Contains(t, genCode, "// session.Connected\n")
	assert.Contains(t, genCode, "// session.Disconnected\n")
	assert.Contains(t, genCode, "// session.Roster\n")
	assert.Contains(t, genCode, "// isc.Inbox\n")
	assert.Contains(t, genCode, "// isc.Outbound\n")
	assert.Contains(t, genCode, "// isc.Arrived\n")
	assert.Contains(t, genCode, "// isc.Buried\n")
	assert.Contains(t, genCode, "// isc.Parking\n")
	assert.Contains(t, genCode, "// physics.Transform2D\n")
	assert.Contains(t, genCode, "// physics.Velocity2D\n")
	assert.Contains(t, genCode, "// physics.Body2D\n")
	assert.Contains(t, genCode, "// physics.ActiveContacts\n")
	assert.Contains(t, genCode, "// fullshard.Steer\n")
	assert.Contains(t, genCode, "// fullshard.Score\n")

	// Add a runtime test in the generated package that constructs world.NewDefinition(Definition()),
	// binds WireCatalog, verifies every registered type uses a generated codec, and ticks the shard.
	testSrc := `package fullshard

import (
	"testing"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

func TestGeneratedDefinitionRuns(t *testing.T) {
	def := Definition()
	w, err := world.NewDefinition(def)
	if err != nil {
		t.Fatalf("world.NewDefinition: %v", err)
	}
	defer func() { _ = w.Close() }()

	cat, err := WireCatalog(w.Schema())
	if err != nil {
		t.Fatalf("WireCatalog: %v", err)
	}
	for _, entry := range cat.Entries() {
		if !entry.Codec.Generated() {
			t.Fatalf("entry %s did not bind a generated codec", entry.Name)
		}
	}
	if err := w.BindCodecs(cat.Codecs()); err != nil {
		t.Fatalf("BindCodecs: %v", err)
	}

	p := world.PlayerIdentity("alice")
	if _, err := w.Tick(world.InputItem{Sender: world.HostIdentity, Body: session.Connected{Identity: p}}); err != nil {
		t.Fatalf("tick connect: %v", err)
	}
	res, err := w.Tick(world.InputItem{Sender: p, Seq: 1, Body: steer{DX: 3, DY: 4}})
	if err != nil {
		t.Fatalf("tick steer: %v", err)
	}
	if len(res.Replies) != 1 || res.Replies[0].Code != world.CodeOK {
		t.Fatalf("unexpected replies: %+v", res.Replies)
	}
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "game_test.go"), []byte(testSrc), 0o600))

	cmd := exec.CommandContext(t.Context(), "go", "test", "-count", "1", pat) // #nosec G204 -- fixed test target
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go test generated framework shard:\n%s", string(out))
}
