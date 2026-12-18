package wiregen_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/kitchen"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/physicsgame"
)

// TestCheckedInOutputsAreCurrent runs the generator over the packages whose generated files are
// checked in, and requires that it would write nothing: what `world gen --check` does.
func TestCheckedInOutputsAreCurrent(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		patterns []string
		lock     string
		files    int
	}{
		"kitchen":     {patterns: []string{kitchenPkg, pantryPkg}, lock: kitchen.WireLock(), files: 4},
		"physicsgame": {patterns: []string{physicsGamePkg}, lock: physicsgame.WireLock(), files: 3},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			result, err := wiregen.Generate(wiregen.Options{Patterns: tc.patterns})
			require.NoError(t, err)
			assert.Empty(t, result.Findings, "the Go types and world.lock differ")
			assert.Empty(t, result.Stale(), "generated files are out of date")
			assert.Len(t, result.Files, tc.files)

			embedded, err := wire.ParseLock(tc.lock)
			require.NoError(t, err)
			assert.Equal(t, result.Lock.Hash(), embedded.Hash())
		})
	}
}

// TestGenerateRefusesWhatItCannotRead checks that unreadable source fails with a clear error and
// location, never silently dropping a type.
func TestGenerateRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		is   error
		says string
	}{
		"stray":      {is: wiregen.ErrSource, says: "stray.go:14"},
		"dynamic":    {is: wiregen.ErrSource, says: "dynamic.go:13"},
		"unexported": {is: wire.ErrSchema, says: "unexported.A.hidden is unexported"},
		"nothing":    {is: wiregen.ErrSource, says: "no world registrations"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := wiregen.Generate(wiregen.Options{Patterns: []string{"./testdata/" + name}})
			require.ErrorIs(t, err, tc.is)
			require.ErrorContains(t, err, tc.says)
		})
	}
}

// TestGenerateReplacesStaleCode verifies that stale, non-compiling wire.gen.go files do not block
// regeneration.
func TestGenerateReplacesStaleCode(t *testing.T) {
	t.Parallel()

	result, err := wiregen.Generate(wiregen.Options{Patterns: []string{"./testdata/stale"}})
	require.NoError(t, err)
	require.Len(t, result.Stale(), 3, "the lock, the .proto file and the Go file")

	for _, f := range result.Files {
		if filepath.Base(f.Path) == wiregen.GenFileName {
			assert.Contains(t, string(f.Content), "wireAppendHealth")
			assert.NotContains(t, string(f.Content), "Gone")
		}
	}
}

// TestGeneratePackageMain verifies that static wiregen works directly in package main, with no
// import-by-driver restriction.
func TestGeneratePackageMain(t *testing.T) {
	t.Parallel()

	pat := tempPackage(t, `package main

import "github.com/argus-labs/world-engine/world"

type pos struct {
	X int32
	Y int32
}

type game struct {
	positions world.Table[pos]
}

func (*game) Update(*world.Context) {}

func newGame(reg *world.Registry) *game {
	return &game{positions: world.NewTable[pos](reg, "game.Pos", world.Public)}
}

func main() {
	_ = WireLock()
	_ = WireCodecs()
}
`)

	result, err := wiregen.Generate(wiregen.Options{Patterns: []string{pat}})
	require.NoError(t, err)
	require.NoError(t, result.Write())

	// Second run is clean (0 stale) and compiles package main with wire.gen.go on disk.
	again, err := wiregen.Generate(wiregen.Options{Patterns: []string{pat}})
	require.NoError(t, err)
	assert.Empty(t, again.Stale())

	var genCode string

	for _, f := range result.Files {
		if filepath.Base(f.Path) == wiregen.GenFileName {
			genCode = string(f.Content)
		}
	}

	assert.Contains(t, genCode, "package main\n")
	assert.Contains(t, genCode, "//go:embed world.lock\n")
	assert.Contains(t, genCode, "func WireCatalog(")
	assert.Contains(t, genCode, "wireAppendPos")
}

// TestGenerateGameDefinitionAllForms checks all four accepted //world:game constructor signatures
// and verifies the generated Definition(...) parses cleanly and emits the expected server.Define
// call. (Uses GenerateNoCompile until world/server is ported to v3 in Wave 4.)
func TestGenerateGameDefinitionAllForms(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		body string
		want []string
	}{
		"direct concrete game": {
			body: `//world:game
func NewGame(reg *world.Registry) *Game {
	world.NewTable[Pos](reg, "g.Pos", world.Public)
	return &Game{}
}`,
			want: []string{
				"func Definition(configure ...func(*server.Options)) world.Definition {",
				"return server.Define(world.MakeFactory(NewGame), WireLock(), WireCodecs(), configure...)",
			},
		},
		"direct world.Game interface": {
			body: `//world:game
func NewGame(reg *world.Registry) world.Game {
	world.NewTable[Pos](reg, "g.Pos", world.Public)
	return &Game{}
}`,
			want: []string{
				"func Definition(configure ...func(*server.Options)) world.Definition {",
				"return server.Define(NewGame, WireLock(), WireCodecs(), configure...)",
			},
		},
		"direct with extra parameters": {
			body: `//world:game
func NewGame(reg *world.Registry, seed int64, name string) *Game {
	world.NewTable[Pos](reg, "g.Pos", world.Public)
	return &Game{}
}`,
			want: []string{
				"func Definition(arg0 int64, arg1 string, configure ...func(*server.Options)) world.Definition {",
				"return server.Define(func(reg *world.Registry) world.Game {",
				"return NewGame(reg, arg0, arg1)",
				"}, WireLock(), WireCodecs(), configure...)",
			},
		},
		"factory builder returning world.Factory": {
			body: `//world:game
func Configure(seed int64) world.Factory {
	return func(reg *world.Registry) world.Game {
		world.NewTable[Pos](reg, "g.Pos", world.Public)
		return &Game{}
	}
}`,
			want: []string{
				"func Definition(arg0 int64, configure ...func(*server.Options)) world.Definition {",
				"return server.Define(Configure(arg0), WireLock(), WireCodecs(), configure...)",
			},
		},
		"factory builder returning concrete func": {
			body: `//world:game
func Configure(seed int64) func(*world.Registry) *Game {
	return func(reg *world.Registry) *Game {
		world.NewTable[Pos](reg, "g.Pos", world.Public)
		return &Game{}
	}
}`,
			want: []string{
				"func Definition(arg0 int64, configure ...func(*server.Options)) world.Definition {",
				"return server.Define(world.MakeFactory(Configure(arg0)), WireLock(), WireCodecs(), configure...)",
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pat := tempPackage(t, `package gameform

import "github.com/argus-labs/world-engine/world"

type Pos struct{ X int32 }
type Game struct{}
func (*Game) Update(*world.Context) {}

`+tc.body+"\n")

			res, err := wiregen.GenerateNoCompile(wiregen.Options{Patterns: []string{pat}})
			require.NoError(t, err)

			var genCode string

			for _, f := range res.Files {
				if filepath.Base(f.Path) == wiregen.GenFileName {
					genCode = string(f.Content)
				}
			}

			require.NotEmpty(t, genCode)
			_, parseErr := parser.ParseFile(token.NewFileSet(), wiregen.GenFileName, genCode, parser.AllErrors)
			require.NoError(t, parseErr)

			for _, want := range tc.want {
				assert.Contains(t, genCode, want)
			}
		})
	}

	t.Run("rejects invalid //world:game signatures", func(t *testing.T) {
		t.Parallel()

		for name, fnDecl := range map[string]string{
			"wrong return": `//world:game
func Bad(reg *world.Registry) int { world.NewTable[Pos](reg, "g.Pos"); return 0 }`,
			"variadic": `//world:game
func Bad(reg *world.Registry, extra ...int) *Game { world.NewTable[Pos](reg, "g.Pos"); return &Game{} }`,
			"method": `//world:game
func (*Game) Bad(reg *world.Registry) *Game { world.NewTable[Pos](reg, "g.Pos"); return &Game{} }`,
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				pat := tempPackage(t, `package badgame

import "github.com/argus-labs/world-engine/world"

type Pos struct{ X int32 }
type Game struct{}
func (*Game) Update(*world.Context) {}

`+fnDecl+"\n")
				_, err := wiregen.Load(".", pat)
				require.ErrorIs(t, err, wiregen.ErrSource)
				require.ErrorContains(t, err, "//world:game")
			})
		}
	})
}

// evolving is a copy of the evolve fixture that a test edits and regenerates.
type evolving struct {
	t   *testing.T
	dir string
}

func newEvolving(t *testing.T) *evolving {
	t.Helper()

	//nolint:usetesting // t.TempDir is outside the module, where the copy could not import anything
	dir, err := os.MkdirTemp("testdata", "run-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })

	source, err := os.ReadFile(filepath.Join("testdata", "evolve", "evolve.go"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "evolve.go"), source, 0o600))

	return &evolving{t: t, dir: dir}
}

func (e *evolving) path(name string) string {
	return filepath.Join(e.dir, name)
}

func (e *evolving) read(name string) string {
	e.t.Helper()

	content, err := os.ReadFile(e.path(name))
	require.NoError(e.t, err)

	return string(content)
}

func (e *evolving) edit(name, old, replacement string) {
	e.t.Helper()

	content := e.read(name)
	require.Equal(e.t, 1, strings.Count(content, old), "%q in %s", old, name)
	require.NoError(e.t, os.WriteFile(e.path(name), []byte(strings.Replace(content, old, replacement, 1)), 0o600))
}

func (e *evolving) generate(opts wiregen.Options) (*wiregen.Result, error) {
	opts.Patterns = []string{"./" + filepath.ToSlash(e.dir)}

	return wiregen.Generate(opts)
}

func (e *evolving) current() {
	e.t.Helper()

	result, err := e.generate(wiregen.Options{})
	require.NoError(e.t, err)
	require.Empty(e.t, result.Findings)
	require.Empty(e.t, result.Stale())
}

func (e *evolving) stale() []string {
	e.t.Helper()

	result, err := e.generate(wiregen.Options{})
	require.NoError(e.t, err)

	stale := result.Stale()

	names := make([]string, 0, len(stale))
	for _, path := range stale {
		names = append(names, filepath.Base(path))
	}

	return names
}

func (e *evolving) write(opts wiregen.Options) *wiregen.Result {
	e.t.Helper()

	result, err := e.generate(opts)
	require.NoError(e.t, err)
	require.NoError(e.t, result.Write())
	e.current()

	return result
}

func TestGenerateDetectsDrift(t *testing.T) {
	t.Parallel()

	e := newEvolving(t)

	assert.ElementsMatch(t, []string{"world.lock", "evolve.proto", "wire.gen.go"}, e.stale())
	e.write(wiregen.Options{})

	// A generated file edited by hand.
	e.edit("wire.gen.go", "wire.AppendSint(b, 1, v.HP)", "wire.AppendSint(b, 9, v.HP)")
	assert.Equal(t, []string{"wire.gen.go"}, e.stale())
	e.write(wiregen.Options{})

	// A generated file removed.
	require.NoError(t, os.Remove(e.path("evolve.proto")))
	assert.Equal(t, []string{"evolve.proto"}, e.stale())
	e.write(wiregen.Options{})

	// The lock edited by hand: history check refuses it.
	e.edit("world.lock", "HP sint64 = 1", "HP sint64 = 7")

	_, err := e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wire.ErrLockHistory)
	require.ErrorContains(t, err, "run `world gen` again")
	e.edit("world.lock", "HP sint64 = 7", "HP sint64 = 1")
	e.current()

	// The same edit with the history deleted starts a new history whose numbers are truth.
	sealed := e.read("world.lock")
	pinned, _, _ := strings.Cut(sealed, "\nrevision ")
	require.NoError(t, os.WriteFile(e.path("world.lock"),
		[]byte(strings.Replace(pinned, "HP sint64 = 1", "HP sint64 = 7", 1)), 0o600))
	assert.ElementsMatch(t, []string{"world.lock", "evolve.proto", "wire.gen.go"}, e.stale())
	require.NoError(t, os.WriteFile(e.path("world.lock"), []byte(sealed), 0o600))
	e.current()

	// Non-canonical lock formatting.
	e.edit("world.lock", "epoch 1\n", "epoch 1\n\n# reviewed\n")
	assert.Equal(t, []string{"world.lock"}, e.stale())
	e.write(wiregen.Options{})

	// A Go type edited.
	e.edit("evolve.go", "\tHP    int\n", "\tHP    int\n\tRegen int\n")
	assert.ElementsMatch(t, []string{"world.lock", "evolve.proto", "wire.gen.go"}, e.stale())
}

func TestGenerateRefusesTheOldLockName(t *testing.T) {
	t.Parallel()

	e := newEvolving(t)
	e.write(wiregen.Options{})
	lock := e.read("world.lock")
	require.NoError(t, os.Rename(e.path("world.lock"), e.path("cardinal.lock")))

	result, err := e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrOldLock)
	assert.Nil(t, result)
	require.ErrorContains(t, err, "git mv cardinal.lock world.lock")
	assert.NoFileExists(t, e.path("world.lock"))

	require.NoError(t, os.Rename(e.path("cardinal.lock"), e.path("world.lock")))
	e.current()
	assert.Equal(t, lock, e.read("world.lock"))
}

func TestGenerateRefusesTheOldLockNameWherePassed(t *testing.T) {
	t.Parallel()

	e := newEvolving(t)
	e.write(wiregen.Options{})
	require.NoError(t, os.Rename(e.path("world.lock"), e.path("cardinal.lock")))

	result, err := e.generate(wiregen.Options{LockPath: e.path("cardinal.lock")})
	require.ErrorIs(t, err, wiregen.ErrOldLock)
	assert.Nil(t, result)
	require.ErrorContains(t, err, "git mv cardinal.lock world.lock")
}

func TestGenerateChecksTheLocksActualName(t *testing.T) {
	t.Parallel()

	t.Run("both names: world.lock is the lock", func(t *testing.T) {
		t.Parallel()

		e := newEvolving(t)
		e.write(wiregen.Options{})
		require.NoError(t, os.WriteFile(e.path("cardinal.lock"), []byte(e.read("world.lock")), 0o600))
		e.current()
	})

	t.Run("a custom path cannot remove the package's embedded lock", func(t *testing.T) {
		t.Parallel()

		e := newEvolving(t)
		e.write(wiregen.Options{})

		for _, name := range []string{"custom.lock", "other/world.lock"} {
			_, err := e.generate(wiregen.Options{LockPath: e.path(name)})
			require.ErrorIs(t, err, wiregen.ErrSource)
		}

		require.NoError(t, os.Rename(e.path("world.lock"), e.path("cardinal.lock")))
		_, err := e.generate(wiregen.Options{LockPath: e.path("custom.lock")})
		require.ErrorIs(t, err, wiregen.ErrOldLock)
	})

	t.Run("a standalone custom lock still works", func(t *testing.T) {
		t.Parallel()

		e := newEvolving(t)
		result, err := e.generate(wiregen.Options{LockPath: e.path("custom.lock")})
		require.NoError(t, err)
		require.NoError(t, result.Write())
		assert.FileExists(t, e.path("custom.lock"))
		assert.NotContains(t, e.read("wire.gen.go"), "//go:embed")
	})

	t.Run("outputs must have distinct paths", func(t *testing.T) {
		t.Parallel()

		e := newEvolving(t)
		for _, name := range []string{"world.lock", "wire.gen.go"} {
			_, err := e.generate(wiregen.Options{ProtoPath: e.path(name)})
			require.ErrorIs(t, err, wiregen.ErrSource)
		}
	})

	t.Run("a cardinal.lock that links to nothing is there", func(t *testing.T) {
		t.Parallel()

		e := newEvolving(t)
		e.write(wiregen.Options{})
		require.NoError(t, os.Remove(e.path("world.lock")))
		require.NoError(t, os.Symlink("gone.lock", e.path("cardinal.lock")))

		_, err := e.generate(wiregen.Options{})
		require.ErrorIs(t, err, wiregen.ErrOldLock)
	})

	t.Run("a lookup that fails is reported, not read as no lock", func(t *testing.T) {
		t.Parallel()

		if os.Geteuid() == 0 {
			t.Skip("root reads a directory without permissions")
		}

		e := newEvolving(t)
		e.write(wiregen.Options{})

		locked := e.path("locked")
		require.NoError(t, os.Mkdir(locked, 0o700))
		require.NoError(t, os.Chmod(locked, 0))
		t.Cleanup(func() { assert.NoError(t, os.Chmod(locked, 0o700)) })

		_, err := e.generate(wiregen.Options{LockPath: filepath.Join(locked, "world.lock")})
		require.ErrorIs(t, err, wiregen.ErrSource)
	})
}

func TestGenerateFollowsTheSchema(t *testing.T) {
	t.Parallel()

	e := newEvolving(t)

	first := e.write(wiregen.Options{})
	require.Equal(t, uint32(1), first.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "  HP sint64 = 1\n  Max sint64 = 2\n  Armor float = 3\n")
	assert.Contains(t, e.read("wire.gen.go"), "//go:embed world.lock")
	assert.Contains(t, e.read("evolve.proto"), "package evolve;")

	// A field added in front of the others: compatible, and the old numbers stay.
	e.edit("evolve.go", "\tHP    int\n", "\tShield int\n\tHP    int\n")

	added := e.write(wiregen.Options{})
	require.Len(t, added.Findings, 1)
	assert.Equal(t, wire.FieldAdded, added.Findings[0].Change)
	assert.Equal(t, uint32(1), added.Lock.Epoch)
	assert.Contains(
		t,
		e.read("world.lock"),
		"  HP sint64 = 1\n  Max sint64 = 2\n  Armor float = 3\n  Shield sint64 = 4\n",
	)

	// A field renamed without a note is breaking.
	e.edit("evolve.go", "\tHP    int\n", "\tCurrent int\n")

	refused, err := e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrBreaking)
	require.NotNil(t, refused)
	assert.True(t, wire.Breaking(refused.Findings))
	assert.Empty(t, refused.Files, "nothing is offered for writing")

	// A note that names nothing is an error and not a silent no-op.
	_, err = e.generate(wiregen.Options{Renames: []wire.Rename{{From: "evolve.Health.Hp", To: "Current"}}})
	require.ErrorIs(t, err, wiregen.ErrSource)
	require.ErrorContains(t, err, "evolve.Health.Hp")

	// With the note the field keeps its number.
	renamed := e.write(wiregen.Options{Renames: []wire.Rename{{From: "evolve.Health.HP", To: "Current"}}})
	assert.False(t, wire.Breaking(renamed.Findings))
	assert.Equal(t, uint32(1), renamed.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "  Current sint64 = 1\n")
	assert.Contains(t, e.read("wire.gen.go"), "wire.AppendSint(b, 1, v.Current)")

	// Renaming a Go struct type does not change the wire schema or lock in v3; only wire.gen.go
	// updates to the new Go type name.
	lockBeforeGoRename := e.read("world.lock")
	e.edit("evolve.go", "type Position struct {", "type Place struct {")
	e.edit("evolve.go", "world.Table[Position]", "world.Table[Place]")
	e.edit("evolve.go", "world.NewTable[Position](", "world.NewTable[Place](")

	goRenamed := e.write(wiregen.Options{})
	assert.Empty(t, goRenamed.Findings)
	assert.Equal(t, lockBeforeGoRename, e.read("world.lock"))
	assert.Contains(t, e.read("wire.gen.go"), "*Place")
	e.current()

	// Renaming the explicit wire name with rename notes preserves the type ID and nested struct.
	e.edit("evolve.go", `"evolve.Position"`, `"evolve.Place"`)

	moved := e.write(wiregen.Options{Renames: []wire.Rename{
		{From: "evolve.Position", To: "evolve.Place"},
		{From: "evolve.Position.At", To: "evolve.Place.At"},
	}})
	assert.False(t, wire.Breaking(moved.Findings))

	was, _ := renamed.Lock.Type("evolve.Position")
	now, ok := moved.Lock.Type("evolve.Place")
	require.True(t, ok)
	assert.Equal(t, was.ID, now.ID)

	// Removing a public table and retyping a field is breaking and bumps the epoch.
	e.edit("evolve.go", "\tLegacy   world.Table[Legacy]\n", "")
	e.edit("evolve.go", "\t\tLegacy:   world.NewTable[Legacy](reg, \"evolve.Legacy\", world.Public),\n", "")
	e.edit("evolve.go", "\tArmor float32\n", "\tArmor float64\n")

	_, err = e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrBreaking)

	broken := e.write(wiregen.Options{AllowBreaking: true})
	assert.Equal(t, uint32(2), broken.Lock.Epoch)

	lock := e.read("world.lock")
	assert.Contains(t, lock, "epoch 2\n")
	assert.Contains(t, lock, "  reserved 3 Armor\n")
	assert.Contains(t, lock, "  Armor double = 5\n")
	assert.Regexp(t, `retired \d+ evolve\.Legacy\n`, lock)
	assert.Contains(t, e.read("evolve.proto"), "reserved 3;")

	for _, older := range []*wire.Lock{first.Lock, added.Lock, renamed.Lock, moved.Lock} {
		assert.NotEqual(t, older.Hash(), broken.Lock.Hash())
	}
}
