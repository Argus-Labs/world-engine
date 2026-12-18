package wiregen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/foreign/useall"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/foreign/usealpha"
)

const (
	foreignPkg = "github.com/argus-labs/world-engine/world/wiregen/testdata/foreign"
	physicsPkg = "github.com/argus-labs/world-engine/world/physics"
)

func registered(decls []wire.Decl) []string {
	names := make([]string, 0, len(decls))
	for _, decl := range decls {
		names = append(names, decl.Name)
	}

	return names
}

// TestLoadTracesForeignConstructors verifies that calls into foreign helper packages trace ONLY
// the constructors reachable from the named packages, leaving unrelated registrations out.
func TestLoadTracesForeignConstructors(t *testing.T) {
	t.Parallel()

	t.Run("one constructor of several, including internal helper", func(t *testing.T) {
		t.Parallel()

		source, err := wiregen.Load(".", "./testdata/foreign/usealpha")
		require.NoError(t, err)

		assert.Equal(t, []string{"alpha.A", "alpha.A2", "usealpha.Own"}, registered(source.Decls))

		require.Len(t, source.Packages, 1)
		assert.Equal(t, foreignPkg+"/usealpha", source.Packages[0].Path)
		assert.Equal(t, []string{"usealpha.Own"}, registered(source.Packages[0].Decls))

		require.Len(t, source.Foreign, 1)
		assert.Equal(t, foreignPkg+"/lib", source.Foreign[0].Path)
		assert.Equal(t, []string{"alpha.A", "alpha.A2"}, registered(source.Foreign[0].Decls))

		fromSource, err := wire.Build(source.Decls)
		require.NoError(t, err)
		assert.Equal(t, reflected(t, world.MakeFactory(usealpha.NewGame)), fromSource)
	})

	t.Run("factory vars, factory functions, and multi-hop foreign calls", func(t *testing.T) {
		t.Parallel()

		source, err := wiregen.Load(".", "./testdata/foreign/useall")
		require.NoError(t, err)

		assert.Equal(t, []string{"beta.B", "deep.Ping", "delta.D", "gamma.C"}, registered(source.Decls))

		paths := make([]string, 0, len(source.Foreign))
		for _, pkg := range source.Foreign {
			paths = append(paths, pkg.Path)
		}

		assert.Equal(t, []string{foreignPkg + "/deep", foreignPkg + "/lib"}, paths)

		// The game registers nothing itself and still owns world.lock.
		require.Len(t, source.Packages, 1)
		assert.Equal(t, foreignPkg+"/useall", source.Packages[0].Path)
		assert.Empty(t, source.Packages[0].Decls)

		fromSource, err := wire.Build(source.Decls)
		require.NoError(t, err)
		assert.Equal(t, reflected(t, world.MakeFactory(useall.NewGame)), fromSource)
	})

	t.Run("shared internal helper reached from two constructors is traced once", func(t *testing.T) {
		t.Parallel()

		source, err := wiregen.Load(".", "./testdata/foreign/useshared")
		require.NoError(t, err)

		assert.Equal(t, []string{"left.Row", "right.Row", "shared.Shared"}, registered(source.Decls))
	})

	t.Run("foreign unexported type fails clearly unless package is in Patterns", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package usehidden

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/foreign/lib"
)

func Register(reg *world.Registry) {
	lib.NewHidden(reg)
}
`)
		_, err := wiregen.Generate(wiregen.Options{Patterns: []string{pat}})
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "unexported type hidden")
		require.ErrorContains(t, err, foreignPkg+"/lib")
	})
}

type physicsFixture struct {
	t   *testing.T
	dir string
}

func newPhysicsFixture(t *testing.T) *physicsFixture {
	t.Helper()

	//nolint:usetesting // must stay inside the Go module so packages.Load resolves world imports
	dir, err := os.MkdirTemp("testdata", "run-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })

	source, err := os.ReadFile(filepath.Join("testdata", "physicsgame", "physicsgame.go"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "physicsgame.go"), source, 0o600))

	return &physicsFixture{t: t, dir: dir}
}

func (f *physicsFixture) generate(opts wiregen.Options) (*wiregen.Result, error) {
	opts.Patterns = []string{"./" + filepath.ToSlash(f.dir)}

	return wiregen.Generate(opts)
}

func (f *physicsFixture) read(name string) string {
	f.t.Helper()

	data, err := os.ReadFile(filepath.Join(f.dir, name))
	require.NoError(f.t, err)

	return string(data)
}

func (f *physicsFixture) edit(old, replacement string) {
	f.t.Helper()

	content := f.read("physicsgame.go")
	require.Equal(f.t, 1, strings.Count(content, old), "%q in physicsgame.go", old)
	require.NoError(f.t, os.WriteFile(
		filepath.Join(f.dir, "physicsgame.go"),
		[]byte(strings.Replace(content, old, replacement, 1)),
		0o600,
	))
}

// TestGeneratePhysicsFrameworkConstructor exercises physics.NewSpace inline codec generation,
// WithPublicMotion() visibility toggling, and rejection of dynamic SpaceOption arguments.
func TestGeneratePhysicsFrameworkConstructor(t *testing.T) {
	t.Parallel()

	f := newPhysicsFixture(t)

	res, err := f.generate(wiregen.Options{})
	require.NoError(t, err)
	require.NoError(t, res.Write())

	// Every generated file belongs to the game package; nothing is written into world/physics.
	home, err := filepath.Abs(f.dir)
	require.NoError(t, err)
	require.Len(t, res.Files, 3)

	for _, file := range res.Files {
		assert.Equal(t, home, filepath.Dir(file.Path), file.Path)
	}

	require.Len(t, res.Foreign, 1)
	assert.Equal(t, physicsPkg, res.Foreign[0].Path)
	assert.Equal(t,
		[]string{"physics.ActiveContacts", "physics.Body2D", "physics.Transform2D", "physics.Velocity2D"},
		registered(res.Foreign[0].Decls),
	)
	assert.NoFileExists(t, filepath.Join(res.Foreign[0].Dir, wiregen.GenFileName))
	assert.NoFileExists(t, filepath.Join(res.Foreign[0].Dir, wire.LockFileName))

	// Default physics.NewSpace keeps Transform2D and Velocity2D private, and generates inline codecs.
	lock := f.read("world.lock")
	assert.Contains(t, lock, "\ntable physics.Transform2D = ")
	assert.Contains(t, lock, "\ntable physics.Velocity2D = ")
	assert.NotContains(t, f.read("physicsgame.proto"), "physics_Transform2D")
	assert.Contains(t, f.read("wire.gen.go"), "// physics.Transform2D\n")
	assert.Contains(t, res.Summary(), "included from "+physicsPkg)

	// Enabling physics.WithPublicMotion() makes Transform2D and Velocity2D public (compatible!).
	f.edit(
		"physics.NewSpace(reg, physics.WithGravity(physics.Vec2{Y: -10}))",
		"physics.NewSpace(reg, physics.WithGravity(physics.Vec2{Y: -10}), physics.WithPublicMotion())",
	)

	grown, err := f.generate(wiregen.Options{})
	require.NoError(t, err)
	require.NoError(t, grown.Write())
	assert.False(t, wire.Breaking(grown.Findings))
	assert.Equal(t, uint32(1), grown.Lock.Epoch)

	lock = f.read("world.lock")
	assert.Contains(t, lock, "\npublic table physics.Transform2D = ")
	assert.Contains(t, lock, "\npublic table physics.Velocity2D = ")
	assert.Contains(t, lock, "\ntable physics.Body2D = ")
	assert.Contains(t, lock, "\nvar physics.ActiveContacts = ")
	assert.Contains(t, f.read("physicsgame.proto"), "message physics_Transform2D {")
	assert.Contains(t, f.read("physicsgame.proto"), "message physics_Velocity2D {")

	// Dynamic physics.SpaceOption variable is rejected with exact file:line.
	f.edit(
		"physics.WithPublicMotion()",
		"dynOpt",
	)
	f.edit(
		"// Score counts ticks simulated.",
		"var dynOpt = physics.WithPublicMotion()\n\n// Score counts ticks simulated.",
	)

	_, err = f.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrSource)
	require.ErrorContains(t, err, "physicsgame.go:")
	require.ErrorContains(t, err, "physics.NewSpace option")
}

// TestHomePackageSkipsMainDriver checks that when a pattern selects both a package main driver
// (which registers nothing itself) and a game package (which calls physics.NewSpace), the lock
// lives in the game package.
func TestHomePackageSkipsMainDriver(t *testing.T) {
	t.Parallel()

	//nolint:usetesting // must stay inside the Go module so packages.Load resolves world imports
	root, err := os.MkdirTemp("testdata", "run-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(root)) })

	gameDir := filepath.Join(root, "game")
	cmdDir := filepath.Join(root, "cmd")

	require.NoError(t, os.MkdirAll(gameDir, 0o750))
	require.NoError(t, os.MkdirAll(cmdDir, 0o750))

	require.NoError(t, os.WriteFile(filepath.Join(gameDir, "game.go"), []byte(`package game

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
)

type Game struct{ Space *physics.Space }
func (*Game) Update(*world.Context) {}
func New(reg *world.Registry) *Game { return &Game{Space: physics.NewSpace(reg)} }
`), 0o600))

	gameImport := "github.com/argus-labs/world-engine/world/wiregen/" + filepath.ToSlash(gameDir)
	require.NoError(t, os.WriteFile(filepath.Join(cmdDir, "main.go"), []byte(`package main

import (
	"github.com/argus-labs/world-engine/world"
	"`+gameImport+`"
)

func main() { _, _ = world.New(world.MakeFactory(game.New)) }
`), 0o600))

	res, err := wiregen.Generate(wiregen.Options{Patterns: []string{"./" + filepath.ToSlash(root) + "/..."}})
	require.NoError(t, err)

	wantLock, err := filepath.Abs(filepath.Join(gameDir, "world.lock"))
	require.NoError(t, err)
	assert.Equal(t, wantLock, res.LockPath)
}
