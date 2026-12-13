package wiregen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/intershard"
	"github.com/argus-labs/world-engine/pkg/world/session"
	"github.com/argus-labs/world-engine/pkg/world/wire"
	"github.com/argus-labs/world-engine/pkg/world/wiregen"
	"github.com/argus-labs/world-engine/pkg/world/wiregen/testdata/foreign/useall"
	"github.com/argus-labs/world-engine/pkg/world/wiregen/testdata/foreign/usealpha"
	"github.com/argus-labs/world-engine/pkg/world/wiregen/testdata/framework"
)

const (
	foreignPkg    = "github.com/argus-labs/world-engine/pkg/world/wiregen/testdata/foreign"
	sessionPkg    = "github.com/argus-labs/world-engine/pkg/world/session"
	intershardPkg = "github.com/argus-labs/world-engine/pkg/world/intershard"
)

// registered returns the wire names of the registered types of a set of declarations.
func registered(decls []wire.Decl) []string {
	names := make([]string, 0, len(decls))
	for _, decl := range decls {
		names = append(names, decl.Name)
	}

	return names
}

// TestLoadIncludesModulesOfOtherPackages: a module the named packages mention, wherever it
// lives, is part of the shard, and only that module: a package's other modules stay out, since
// the boot check refuses a lock that pins a type the shard does not register.
func TestLoadIncludesModulesOfOtherPackages(t *testing.T) {
	t.Parallel()

	t.Run("one module of several", func(t *testing.T) {
		t.Parallel()

		source, err := wiregen.Load(".", "./testdata/foreign/usealpha")
		require.NoError(t, err)

		// alpha.A2 is registered by a function Alpha reaches, not inside its Module call.
		assert.Equal(t, []string{"alpha.A", "alpha.A2", "usealpha.Own"}, registered(source.Decls))

		require.Len(t, source.Packages, 1)
		assert.Equal(t, foreignPkg+"/usealpha", source.Packages[0].Path)
		assert.Equal(t, []string{"usealpha.Own"}, registered(source.Packages[0].Decls))

		require.Len(t, source.Foreign, 1)
		assert.Equal(t, foreignPkg+"/lib", source.Foreign[0].Path)
		assert.Equal(t, []string{"alpha.A", "alpha.A2"}, registered(source.Foreign[0].Decls))

		// What the generator read from source is what the running shard registers.
		fromSource, err := wire.Build(source.Decls)
		require.NoError(t, err)
		assert.Equal(t, reflected(t, usealpha.Modules()...), fromSource)
	})

	t.Run("every way of naming a module, and a module's own includes", func(t *testing.T) {
		t.Parallel()

		source, err := wiregen.Load(".", "./testdata/foreign/useall")
		require.NoError(t, err)

		// gamma is held in a variable, delta is a variable a function returns, and beta and deep
		// come in a list, deep from a third package that only lib names. The signal deep.Quiet
		// never leaves a tick. alpha, left and right are not mentioned, and lib.E is registered
		// where no module reaches it, which is nothing to a game that does not ask for it.
		assert.Equal(t, []string{"beta.B", "deep.Ping", "delta.D", "gamma.C"}, registered(source.Decls))

		paths := make([]string, 0, len(source.Foreign))
		for _, pkg := range source.Foreign {
			paths = append(paths, pkg.Path)
		}

		assert.Equal(t, []string{foreignPkg + "/deep", foreignPkg + "/lib"}, paths)

		// The game registers nothing itself, and is still where its lock lives.
		require.Len(t, source.Packages, 1)
		assert.Equal(t, foreignPkg+"/useall", source.Packages[0].Path)
		assert.Empty(t, source.Packages[0].Decls)

		fromSource, err := wire.Build(source.Decls)
		require.NoError(t, err)
		assert.Equal(t, reflected(t, useall.Modules()...), fromSource)
	})

	t.Run("a module the generator cannot read", func(t *testing.T) {
		t.Parallel()

		_, err := wiregen.Load(".", "./testdata/foreign/useshared")
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "left and right")
		require.ErrorContains(t, err, foreignPkg+"/lib")
	})

	t.Run("a package named on the command line is read whole", func(t *testing.T) {
		t.Parallel()

		// lib is named, so the mention of lib.Alpha adds nothing: every module of lib is the
		// shard's, and the one it cannot attribute is an error.
		_, err := wiregen.Load(".", "./testdata/foreign/usealpha", "./testdata/foreign/lib")
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "lib.go")
	})
}

// TestStaticSchemaEqualsReflectedSchemaFramework: for a game that includes the framework's
// session signals, the schema read from source is the schema of the running shard.
func TestStaticSchemaEqualsReflectedSchemaFramework(t *testing.T) {
	t.Parallel()

	fromSource := static(t, "./testdata/framework")
	running := reflected(t, framework.Modules()...)

	require.Equal(t, running, fromSource)

	for _, name := range []string{"session.Connected", "session.Disconnected", "session.Started"} {
		typ, ok := fromSource.Type(name)
		require.True(t, ok, name)
		assert.Equal(t, wire.KindSignal, typ.Kind, name)
	}
}

// frameworkGame is a copy of the framework fixture that a test edits and regenerates.
type frameworkGame struct {
	t   *testing.T
	dir string
}

func newFrameworkGame(t *testing.T) *frameworkGame {
	t.Helper()

	// Inside the module, so that the copy can import the packages the fixture does.
	//nolint:usetesting // t.TempDir is outside the module, where the copy could not import anything
	dir, err := os.MkdirTemp("testdata", "run-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })

	source, err := os.ReadFile(filepath.Join("testdata", "framework", "framework.go"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "framework.go"), source, 0o600))

	return &frameworkGame{t: t, dir: dir}
}

func (g *frameworkGame) generate() *wiregen.Result {
	g.t.Helper()

	result, err := wiregen.Generate(wiregen.Options{Patterns: []string{"./" + filepath.ToSlash(g.dir)}})
	require.NoError(g.t, err)

	return result
}

// stale returns the names of the files the generator would write: what `world gen --check`
// fails on.
func (g *frameworkGame) stale() []string {
	g.t.Helper()

	names := []string{}
	for _, path := range g.generate().Stale() {
		names = append(names, filepath.Base(path))
	}

	return names
}

func (g *frameworkGame) read(name string) string {
	g.t.Helper()

	content, err := os.ReadFile(filepath.Join(g.dir, name))
	require.NoError(g.t, err)

	return string(content)
}

func (g *frameworkGame) edit(old, replacement string) {
	g.t.Helper()

	content := g.read("framework.go")
	require.Equal(g.t, 1, strings.Count(content, old), "%q in framework.go", old)

	edited := strings.Replace(content, old, replacement, 1)
	require.NoError(g.t, os.WriteFile(filepath.Join(g.dir, "framework.go"), []byte(edited), 0o600))
}

// TestGenerateCoversFrameworkModules: `world gen` on a game's packages writes a lock that covers
// the framework modules the manifest includes, writes nothing outside the game, and reports the
// lock as out of date the moment the manifest gains another such module.
func TestGenerateCoversFrameworkModules(t *testing.T) {
	t.Parallel()

	g := newFrameworkGame(t)

	result := g.generate()
	require.NoError(t, result.Write())
	assert.Empty(t, g.stale())

	lock := g.read("world.lock")
	assert.Contains(t, lock, "singleton framework.Score = ")
	assert.Contains(t, lock, "signal session.Connected = ")
	assert.Contains(t, lock, "signal session.Disconnected = ")
	assert.Contains(t, lock, "signal session.Started = ")
	assert.NotContains(t, lock, "isc.")

	// Every file is the game's: nothing is generated into the framework's package.
	home, err := filepath.Abs(g.dir)
	require.NoError(t, err)
	require.Len(t, result.Files, 3, "the lock, the .proto file and the game's Go file")

	for _, f := range result.Files {
		assert.Equal(t, home, filepath.Dir(f.Path), f.Path)
	}

	require.Len(t, result.Foreign, 1)
	assert.Equal(t, sessionPkg, result.Foreign[0].Path)
	assert.Equal(t, []string{"session.Connected", "session.Disconnected", "session.Started"},
		registered(result.Foreign[0].Decls))
	assert.NoFileExists(t, filepath.Join(result.Foreign[0].Dir, wiregen.GenFileName))
	assert.NoFileExists(t, filepath.Join(result.Foreign[0].Dir, wire.LockFileName))

	// The generated code holds the game's codecs. The framework's types are coded by the codec
	// wire.Bind builds from reflection: the lock binds with the game's codecs alone.
	code := g.read("wire.gen.go")
	assert.Contains(t, code, "// framework.Score\n")
	assert.NotContains(t, code, "session.")
	assert.Contains(t, result.Summary(), "included from "+sessionPkg)

	// The manifest gains intershard.Module: until the generator runs again the lock is out of date,
	// which is what fails `world gen --check`.
	g.edit("\t\tsession.Module(),\n", "\t\tsession.Module(),\n\t\tintershard.Module(),\n")
	g.edit("\"github.com/argus-labs/world-engine/pkg/world\"\n",
		"\"github.com/argus-labs/world-engine/pkg/world\"\n\t\""+intershardPkg+"\"\n")

	assert.ElementsMatch(t, []string{"world.lock", "framework.proto"}, g.stale())
	assert.NotContains(t, g.read("world.lock"), "isc.", "a check writes nothing")

	grown := g.generate()
	require.NoError(t, grown.Write())
	assert.Empty(t, g.stale())
	assert.False(t, wire.Breaking(grown.Findings), "a module added is compatible")
	assert.Equal(t, uint32(1), grown.Lock.Epoch)

	lock = g.read("world.lock")
	assert.Contains(t, lock, "singleton isc.Inbox = ")
	assert.Contains(t, lock, "signal isc.Arrived = ")
	assert.Contains(t, lock, "struct isc.Mark {")

	// The lock the generator wrote is the one a shard with that manifest boots on.
	shard, err := world.NewWithOptions(world.Options{}, framework.Module(), session.Module(), intershard.Module())
	require.NoError(t, err)

	catalog, err := wire.BindText(shard.Schema(), lock)
	require.NoError(t, err)

	for _, name := range []string{"session.Started", "isc.Inbox", "isc.Arrived"} {
		entry, ok := catalog.ByName(name)
		require.True(t, ok, name)
		assert.False(t, entry.Codec.Generated(), "%s is coded by reflection", name)
	}

	// And the one written before the module was added is refused.
	_, err = wire.BindText(shard.Schema(), string(result.Lock.Format()))
	require.ErrorIs(t, err, wire.ErrLockMismatch)

	// The manifest loses the module again: removing registered types breaks the wire, and the
	// generator says so instead of writing.
	g.edit("\t\tintershard.Module(),\n", "")
	g.edit("\t\""+intershardPkg+"\"\n", "")

	_, err = wiregen.Generate(wiregen.Options{Patterns: []string{"./" + filepath.ToSlash(g.dir)}})
	require.ErrorIs(t, err, wiregen.ErrBreaking)
}

// Before a game declares any types, the package that includes the session module
// owns the lock, even when generation starts at the shard executable.
func TestBareShardKeepsItsLockInTheGamePackage(t *testing.T) {
	t.Parallel()

	const shard = "../../template/bare-bone/shards/game"

	result, err := wiregen.Generate(wiregen.Options{Patterns: []string{shard + "/..."}})
	require.NoError(t, err)
	expected, err := filepath.Abs(filepath.Join(shard, "game", "world.lock"))
	require.NoError(t, err)
	assert.Equal(t, expected, result.LockPath)
	assert.Empty(t, result.Stale())
}

// A game opts in explicitly, and its factory may take configuration. Changing
// the function name must not affect generation or the schema on disk.
func TestGenerateGameDefinition(t *testing.T) {
	t.Parallel()

	g := newFrameworkGame(t)
	require.NoError(t, g.generate().Write())
	before := g.read("world.lock")
	g.edit("func Modules()", "//world:game\nfunc configure(_ world.TickNum)")
	g.edit("type Score struct", "func check() world.Definition { return Definition(3) }\n\ntype Score struct")
	require.NoError(t, g.generate().Write())
	assert.Equal(t, before, g.read("world.lock"))
	assert.Empty(t, g.stale())

	g.edit("func Module()", "//world:game\nfunc Module()")

	_, err := wiregen.Generate(wiregen.Options{Patterns: []string{"./" + filepath.ToSlash(g.dir)}})
	require.ErrorIs(t, err, wiregen.ErrSource)
}
