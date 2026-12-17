package wiregen_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/argus-labs/world-engine/tests/fixtures/combat"
	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
)

// leftOut is the note a .proto file for clients has when it leaves out private types.
const leftOut = "// Private components and singletons, and the structs only they hold, are left out: no client\n" +
	"// receives them."

// requireValidProto requires that the file's description is one protobuf accepts: every message
// a field names is in the file.
func requireValidProto(t *testing.T, file *wiregen.ProtoFile) {
	t.Helper()

	_, err := protodesc.NewFiles(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{file.Descriptor()},
	})
	require.NoError(t, err)
}

// TestClientProtoLeavesOutPrivateTypes: the .proto file `world gen` writes is for clients, and has
// no message for a private component or singleton, or for a struct only those hold. Clients never
// receive them, so no client's code is generated for them. The file says how many it left out,
// and stays a valid protobuf file when nothing is left in it.
func TestClientProtoLeavesOutPrivateTypes(t *testing.T) {
	t.Parallel()

	lock, err := wire.ParseLock(combat.WireLock())
	require.NoError(t, err)

	full, err := wiregen.Proto(lock, "combat")
	require.NoError(t, err)

	client, err := wiregen.ClientProto(lock, "combat")
	require.NoError(t, err)
	requireValidProto(t, client)

	clientLock := lock.WithoutPrivate()
	private := map[string]bool{}

	for _, typ := range lock.Types {
		if _, ok := clientLock.Type(typ.Name); !ok {
			private[typ.Name] = true
		}
	}

	assert.Len(t, private, 2)
	assert.True(t, private["combat.LastHit"])
	assert.True(t, private["combat.ContactPair"], "a struct only private types hold")
	assert.False(t, private["combat.Position"])

	assert.Equal(t, len(private), client.LeftOut)
	assert.Len(t, client.Messages, len(full.Messages)-len(private))

	for _, msg := range client.Messages {
		assert.False(t, private[msg.WireName], msg.WireName)
	}

	assert.Contains(t, string(client.Format()), "\npackage combat;\n\n"+leftOut+"\n")
	assert.NotContains(t, string(full.Format()), leftOut)

	// A lock with no private type gives the file Proto gives.
	public, err := wire.ParseLock("version 1\nepoch 1\n\npublic component shop.Price = 1 {\n  Value fixed = 1\n}\n")
	require.NoError(t, err)

	all, err := wiregen.Proto(public, "shop")
	require.NoError(t, err)

	same, err := wiregen.ClientProto(public, "shop")
	require.NoError(t, err)
	assert.Equal(t, string(all.Format()), string(same.Format()))

	// A lock with nothing a client receives gives a file with no messages.
	hidden, err := wire.ParseLock("version 1\nepoch 1\n\n" +
		"component shop.Ledger = 1 {\n  Rows list<shop.Row> = 1\n}\n\n" +
		"struct shop.Row {\n  Value fixed = 1\n}\n")
	require.NoError(t, err)

	empty, err := wiregen.ClientProto(hidden, "shop")
	require.NoError(t, err)
	requireValidProto(t, empty)
	assert.Empty(t, empty.Messages)
	assert.Equal(t, 2, empty.LeftOut)
	assert.Contains(t, string(empty.Format()), "package shop;\n\n"+leftOut+"\n")
}

// TestGenerateFollowsVisibility walks a component through the visibility changes the lock
// classifies, and a breaking change to it while it is private, and checks what the generator
// writes for each.
func TestGenerateFollowsVisibility(t *testing.T) {
	t.Parallel()

	e := newEvolving(t)

	first := e.write(wiregen.Options{})
	require.Equal(t, uint32(1), first.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "\npublic component evolve.Legacy = ")
	assert.Contains(t, e.read("evolve.proto"), "message Legacy {")

	// Made private: clients stop receiving it, which is breaking and raises the epoch.
	e.edit("evolve.go", "world.Component[Legacy](world.Public)", "world.Component[Legacy](world.Private)")

	refused, err := e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrBreaking)
	require.ErrorContains(t, err, "protocol epoch 1 would become 2")
	require.Len(t, refused.Findings, 1)
	assert.Equal(t, "BREAKING: visibility changed: evolve.Legacy (public -> private)", refused.Findings[0].String())

	// The codecs do not change: a visibility is no part of how a type is encoded.
	flipped, err := e.generate(wiregen.Options{AllowBreaking: true})
	require.NoError(t, err)

	flippedStale := flipped.Stale()

	stale := make([]string, 0, len(flippedStale))
	for _, path := range flippedStale {
		stale = append(stale, filepath.Base(path))
	}

	assert.ElementsMatch(t, []string{"world.lock", "evolve.proto"}, stale)

	hidden := e.write(wiregen.Options{AllowBreaking: true})
	assert.Equal(t, uint32(2), hidden.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "\ncomponent evolve.Legacy = ")
	assert.NotContains(t, e.read("evolve.proto"), "Legacy")
	assert.Contains(t, e.read("evolve.proto"), leftOut)

	// Retyped while private: the server's stored data for the field is lost, so the generator
	// still asks, but no client receives the type and the epoch stays.
	e.edit("evolve.go", "\tNote string\n", "\tNote int\n")

	refused, err = e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrBreaking)
	require.ErrorContains(t, err, "protocol epoch 2 stays")
	require.Len(t, refused.Findings, 1)
	assert.Equal(t, "BREAKING (private): field retyped: evolve.Legacy.Note (string -> sint64)",
		refused.Findings[0].String())

	// The file for clients does not change: it has no part of a private type.
	private, err := e.generate(wiregen.Options{AllowBreaking: true})
	require.NoError(t, err)

	privateStale := private.Stale()

	stale = make([]string, 0, len(privateStale))
	for _, path := range privateStale {
		stale = append(stale, filepath.Base(path))
	}

	assert.ElementsMatch(t, []string{"world.lock", "wire.gen.go"}, stale)

	retyped := e.write(wiregen.Options{AllowBreaking: true})
	assert.Equal(t, uint32(2), retyped.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "  reserved 1 Note\n  Note sint64 = 2\n")
	assert.NotContains(t, e.read("evolve.proto"), "Legacy")

	// Made owner-only: clients gain a type, which is compatible. A constant of the package's own
	// is read as well as the core's.
	e.edit("evolve.go", "world.Component[Legacy](world.Private)", "world.Component[Legacy](mine)")
	e.edit("evolve.go", "// Module declares the types.", "const mine = world.Owner\n\n// Module declares the types.")

	shown := e.write(wiregen.Options{})
	require.Len(t, shown.Findings, 1)
	assert.Equal(t, "compatible: visibility changed: evolve.Legacy (private -> owner)", shown.Findings[0].String())
	assert.Equal(t, uint32(2), shown.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "\nowner component evolve.Legacy = ")
	assert.Contains(t, e.read("evolve.proto"), "message Legacy {")
	assert.NotContains(t, e.read("evolve.proto"), leftOut)

	// Other options are not the generator's concern, however they are passed.
	e.edit("evolve.go", "world.Component[Legacy](mine)", "world.Component[Legacy](every, mine)")
	e.edit("evolve.go", "const mine = world.Owner",
		"const mine = world.Owner\n\nvar every = world.SyncEvery(2)")
	e.current()

	// A second visibility is ambiguous even when the first is the zero value.
	e.edit("evolve.go", "world.Component[Legacy](every, mine)", "world.Component[Legacy](world.Private, mine)")
	_, err = e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrSource)
	require.ErrorContains(t, err, "multiple visibility")
	e.edit("evolve.go", "world.Component[Legacy](world.Private, mine)", "world.Component[Legacy](every, mine)")

	// A visibility the generator cannot read from source is an error, not a guess.
	e.edit("evolve.go", "const mine = world.Owner", "var mine = world.Owner")

	_, err = e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrSource)
	require.ErrorContains(t, err, "visibility")
}
