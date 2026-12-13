package wiregen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/world/wire"
	"github.com/argus-labs/world-engine/pkg/world/wire/internal/kitchen"
	"github.com/argus-labs/world-engine/pkg/world/wire/internal/kitchen/pantry"
	"github.com/argus-labs/world-engine/pkg/world/wire/wiregen"
)

const (
	kitchenPkg = "github.com/argus-labs/world-engine/pkg/world/wire/internal/kitchen"
	pantryPkg  = kitchenPkg + "/pantry"
)

// TestStaticSchemaEqualsReflectedSchemaKitchen: the same as for combat, over a shard of two
// packages that holds every shape the wire carries.
func TestStaticSchemaEqualsReflectedSchemaKitchen(t *testing.T) {
	t.Parallel()

	fromSource := static(t, kitchenPkg, pantryPkg)
	running := reflected(t, kitchen.Module(), pantry.Module())

	require.Equal(t, running, fromSource)

	// Bytes are bytes whichever way the type was read, and a named byte is a number.
	shapes, ok := fromSource.Type("kitchen.Shapes")
	require.True(t, ok)

	for name, want := range map[string]string{
		"Blob": "bytes", "Raw": "bytes<5>", "Hash": "bytes<8>", "Levels": "array<3,uint8>",
		"Blobs": "list<bytes>", "OfHash": "map<sint8,bytes<8>>",
	} {
		field, found := shapes.Field(name)
		require.True(t, found, name)
		assert.Equal(t, want, field.Type.String(), name)
	}

	// The signal that never leaves a tick is not in the schema.
	_, ok = fromSource.Type("kitchen.Whisper")
	assert.False(t, ok)

	// The message type of the outbox is, as an outbox.
	parcel, ok := fromSource.Type("kitchen.Parcel")
	require.True(t, ok)
	assert.Equal(t, wire.KindOutbox, parcel.Kind)
}

// TestCheckedInOutputsAreCurrent runs the generator over the packages whose generated files are
// checked in, and requires that it would write nothing: what `world gen --check` does. It fails
// when a type changes and `world gen` is not run again.
func TestCheckedInOutputsAreCurrent(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		patterns []string
		lock     string
		files    int
	}{
		"kitchen": {patterns: []string{kitchenPkg, pantryPkg}, lock: kitchen.WireLock(), files: 4},
		"combat":  {patterns: []string{combatPkg}, lock: combat.WireLock(), files: 3},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			result, err := wiregen.Generate(wiregen.Options{Patterns: tc.patterns})
			require.NoError(t, err)
			assert.Empty(t, result.Findings, "the Go types and world.lock differ: run `world gen`")
			assert.Empty(t, result.Stale(), "generated files are out of date: run `world gen`")
			assert.Len(t, result.Files, tc.files)

			// The lock the binary embeds is the lock on disk.
			embedded, err := wire.ParseLock(tc.lock)
			require.NoError(t, err)
			assert.Equal(t, result.Lock.Hash(), embedded.Hash())
		})
	}
}

// TestGenerateRefusesWhatItCannotRead: a manifest the generator cannot read is an error that
// says where, and never a schema with a type missing.
func TestGenerateRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		is   error
		says string
	}{
		"stray":      {is: wiregen.ErrSource, says: "stray.go:23"},
		"dynamic":    {is: wiregen.ErrSource, says: "dynamic.go:13"},
		"unexported": {is: wire.ErrSchema, says: "unexported.A.hidden is unexported"},
		"nothing":    {is: wiregen.ErrSource, says: ""},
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

// TestGenerateReplacesStaleCode: generated code left over from before the types changed does
// not compile, and must not stop the generator from replacing it.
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

// evolving is a copy of the evolve fixture that a test edits and regenerates.
type evolving struct {
	t   *testing.T
	dir string
}

func newEvolving(t *testing.T) *evolving {
	t.Helper()

	// Inside the module, so that the copy can import the packages the fixture does.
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

// edit replaces one piece of a file of the copy.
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

// current requires that nothing is out of date.
func (e *evolving) current() {
	e.t.Helper()

	result, err := e.generate(wiregen.Options{})
	require.NoError(e.t, err)
	require.Empty(e.t, result.Findings)
	require.Empty(e.t, result.Stale())
}

// stale returns the names of the files the generator would write.
func (e *evolving) stale() []string {
	e.t.Helper()

	result, err := e.generate(wiregen.Options{})
	require.NoError(e.t, err)

	names := []string{}
	for _, path := range result.Stale() {
		names = append(names, filepath.Base(path))
	}

	return names
}

// write generates and writes, requiring success.
func (e *evolving) write(opts wiregen.Options) *wiregen.Result {
	e.t.Helper()

	result, err := e.generate(opts)
	require.NoError(e.t, err)
	require.NoError(e.t, result.Write())
	e.current()

	return result
}

// TestGenerateDetectsDrift: after a run nothing is out of date, and then any edit to a generated
// file, to the lock or to the Go types is noticed. This is what `world gen --check` reports.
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

	// The lock edited by hand. What it pins no longer matches its history, which then cannot
	// name its ancestors: the generator refuses it, and says how to get back.
	e.edit("world.lock", "HP sint64 = 1", "HP sint64 = 7")

	_, err := e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wire.ErrLockHistory)
	require.ErrorContains(t, err, "run `world gen` again")
	e.edit("world.lock", "HP sint64 = 7", "HP sint64 = 1")
	e.current()

	// The same edit with the history deleted: a lock that starts a new history, whose numbers are
	// the truth. Everything generated from it is now out of date; the lock itself is too, because
	// its fields are no longer in number order and it has no revision line yet.
	sealed := e.read("world.lock")
	pinned, _, _ := strings.Cut(sealed, "\nrevision ")
	require.NoError(t, os.WriteFile(e.path("world.lock"),
		[]byte(strings.Replace(pinned, "HP sint64 = 1", "HP sint64 = 7", 1)), 0o600))
	assert.ElementsMatch(t, []string{"world.lock", "evolve.proto", "wire.gen.go"}, e.stale())
	require.NoError(t, os.WriteFile(e.path("world.lock"), []byte(sealed), 0o600))
	e.current()

	// The lock edited into something that is not its canonical text.
	e.edit("world.lock", "epoch 1\n", "epoch 1\n\n# reviewed\n")
	assert.Equal(t, []string{"world.lock"}, e.stale())
	e.write(wiregen.Options{})

	// A Go type edited.
	e.edit("evolve.go", "\tHP    int\n", "\tHP    int\n\tRegen int\n")
	assert.ElementsMatch(t, []string{"world.lock", "evolve.proto", "wire.gen.go"}, e.stale())
}

// TestGenerateRefusesTheOldLockName: a package with a cardinal.lock and no world.lock is one whose
// lock predates the rename. Generating refuses and says how to move it, so a check fails too and a
// run writes nothing; after the move the lock is the one read.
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

// TestGenerateRefusesTheOldLockNameWherePassed: a lock passed by path under its old name is refused
// before anything is read, so no code is generated that stops embedding it.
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

// TestGenerateChecksTheLocksActualName: the old-name check looks at the pair of files the default
// name means, and only there.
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

// TestGenerateFollowsTheSchema walks a schema through the changes the lock classifies and checks
// what the generator does with each.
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

	// A field renamed. Without a note that is a removal and an addition, which the generator
	// refuses to write.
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

	// With the note the field keeps its number, and the note is needed only once.
	renamed := e.write(wiregen.Options{Renames: []wire.Rename{{From: "evolve.Health.HP", To: "Current"}}})
	assert.False(t, wire.Breaking(renamed.Findings))
	assert.Equal(t, uint32(1), renamed.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "  Current sint64 = 1\n")
	assert.Contains(t, e.read("wire.gen.go"), "wire.AppendSint(b, 1, v.Current)")

	// A type renamed, with a note: it keeps its ID.
	e.edit("evolve.go", "type Position struct {", "type Place struct {")
	e.edit("evolve.go", "world.Component[Position](", "world.Component[Place](")

	moved := e.write(wiregen.Options{Renames: []wire.Rename{{From: "evolve.Position", To: "evolve.Place"}}})
	assert.False(t, wire.Breaking(moved.Findings))

	was, _ := renamed.Lock.Type("evolve.Position")
	now, ok := moved.Lock.Type("evolve.Place")
	require.True(t, ok)
	assert.Equal(t, was.ID, now.ID)

	// A component removed and a field retyped: breaking, written only when that is asked for,
	// and then the protocol epoch goes up and the old numbers are never used again.
	e.edit("evolve.go", "\t\tworld.Component[Legacy](world.Public),\n", "")
	e.edit("evolve.go", "\tArmor float32\n", "\tArmor float64\n")

	_, err = e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrBreaking)
	e.t.Log(err)

	broken := e.write(wiregen.Options{AllowBreaking: true})
	assert.Equal(t, uint32(2), broken.Lock.Epoch)

	lock := e.read("world.lock")
	assert.Contains(t, lock, "epoch 2\n")
	assert.Contains(t, lock, "  reserved 3 Armor\n")
	assert.Contains(t, lock, "  Armor double = 5\n")
	assert.Regexp(t, `retired \d+ evolve\.Legacy\n`, lock)
	assert.Contains(t, e.read("evolve.proto"), "reserved 3;")

	// Every lock on the way descends from the first: a snapshot from any of them still loads.
	for _, older := range []*wire.Lock{first.Lock, added.Lock, renamed.Lock, moved.Lock} {
		assert.NotEqual(t, older.Hash(), broken.Lock.Hash())
	}
}
