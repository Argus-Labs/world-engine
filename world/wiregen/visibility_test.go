package wiregen_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/kitchen"
)

const leftOut = "// Private tables and vars, timers, outboxes, inputs, snapshotters, and the structs only they\n" +
	"// hold, are left out: no client receives them."

func requireValidProto(t *testing.T, file *wiregen.ProtoFile) {
	t.Helper()

	_, err := protodesc.NewFiles(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{file.Descriptor()},
	})
	require.NoError(t, err)
}

func TestClientProtoLeavesOutPrivateTypes(t *testing.T) {
	t.Parallel()

	lock, err := wire.ParseLock(kitchen.WireLock())
	require.NoError(t, err)

	full, err := wiregen.Proto(lock, "kitchen")
	require.NoError(t, err)

	client, err := wiregen.ClientProto(lock, "kitchen")
	require.NoError(t, err)
	requireValidProto(t, client)

	clientLock := lock.WithoutPrivate()
	private := map[string]bool{}

	for _, typ := range lock.Types {
		if _, ok := clientLock.Type(typ.Name); !ok {
			private[typ.Name] = true
		}
	}

	assert.True(t, private["kitchen.Bag"])
	assert.True(t, private["kitchen.Alarm"])
	assert.True(t, private["kitchen.Parcel"])
	assert.True(t, private["kitchen.Ping"])
	assert.True(t, private["kitchen.Ping.Detail"], "a struct only an input holds")
	assert.True(t, private["kitchen.Notes"], "snapshotter")
	assert.True(t, private["pantry.Stock"])
	assert.True(t, private["pantry.Secret"])
	assert.False(t, private["pantry.Jar"], "private table held by owner table kitchen.Ticket")
	assert.False(t, private["kitchen.Scalars"])

	assert.Equal(t, len(private), client.LeftOut)
	// Proto skips KindSnapshotter even in full output.
	assert.Len(t, client.Messages, len(full.Messages)-(len(private)-1))

	for _, msg := range client.Messages {
		assert.False(t, private[msg.WireName], msg.WireName)
	}

	assert.Contains(t, string(client.Format()), "\npackage kitchen;\n\n"+leftOut+"\n")
	assert.NotContains(t, string(full.Format()), leftOut)

	// A lock with no private types produces the same file as Proto.
	public, err := wire.ParseLock("version 3\nepoch 1\n\npublic table shop.Price = 1 {\n  Value fixed = 1\n}\n")
	require.NoError(t, err)

	all, err := wiregen.Proto(public, "shop")
	require.NoError(t, err)

	same, err := wiregen.ClientProto(public, "shop")
	require.NoError(t, err)
	assert.Equal(t, string(all.Format()), string(same.Format()))

	// A lock with nothing a client receives produces a valid empty file.
	hidden, err := wire.ParseLock("version 3\nepoch 1\n\n" +
		"table shop.Ledger = 1 {\n  Rows list<shop.Ledger.Rows> = 1\n}\n\n" +
		"struct shop.Ledger.Rows {\n  Value fixed = 1\n}\n")
	require.NoError(t, err)

	empty, err := wiregen.ClientProto(hidden, "shop")
	require.NoError(t, err)
	requireValidProto(t, empty)
	assert.Empty(t, empty.Messages)
	assert.Equal(t, 2, empty.LeftOut)
	assert.Contains(t, string(empty.Format()), "package shop;\n\n"+leftOut+"\n")
}

func TestGenerateFollowsVisibility(t *testing.T) {
	t.Parallel()

	e := newEvolving(t)

	first := e.write(wiregen.Options{})
	require.Equal(t, uint32(1), first.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "\npublic table evolve.Legacy = ")
	assert.Contains(t, e.read("evolve.proto"), "message Legacy {")

	// Made private: clients stop receiving it, which is breaking and raises the epoch.
	e.edit("evolve.go",
		`world.NewTable[Legacy](reg, "evolve.Legacy", world.Public)`,
		`world.NewTable[Legacy](reg, "evolve.Legacy", world.Private)`,
	)

	refused, err := e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrBreaking)
	require.ErrorContains(t, err, "protocol epoch 1 would become 2")
	require.Len(t, refused.Findings, 1)
	assert.Equal(t, "BREAKING: visibility changed: evolve.Legacy (public -> private)", refused.Findings[0].String())

	// Codecs do not change on a visibility flip.
	flipped, err := e.generate(wiregen.Options{AllowBreaking: true})
	require.NoError(t, err)

	stale := make([]string, 0, len(flipped.Stale()))
	for _, path := range flipped.Stale() {
		stale = append(stale, filepath.Base(path))
	}

	assert.ElementsMatch(t, []string{"world.lock", "evolve.proto"}, stale)

	hidden := e.write(wiregen.Options{AllowBreaking: true})
	assert.Equal(t, uint32(2), hidden.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "\ntable evolve.Legacy = ")
	assert.NotContains(t, e.read("evolve.proto"), "Legacy")
	assert.Contains(t, e.read("evolve.proto"), leftOut)

	// Retyped while private: breaking (private), epoch stays.
	e.edit("evolve.go", "\tNote string\n", "\tNote int\n")

	refused, err = e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrBreaking)
	require.ErrorContains(t, err, "protocol epoch 2 stays")
	require.Len(t, refused.Findings, 1)
	assert.Equal(t, "BREAKING (private): field retyped: evolve.Legacy.Note (string -> sint64)",
		refused.Findings[0].String())

	private, err := e.generate(wiregen.Options{AllowBreaking: true})
	require.NoError(t, err)

	stale = stale[:0]
	for _, path := range private.Stale() {
		stale = append(stale, filepath.Base(path))
	}

	assert.ElementsMatch(t, []string{"world.lock", "wire.gen.go"}, stale)

	retyped := e.write(wiregen.Options{AllowBreaking: true})
	assert.Equal(t, uint32(2), retyped.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "  reserved 1 Note\n  Note sint64 = 2\n")
	assert.NotContains(t, e.read("evolve.proto"), "Legacy")

	// Made owner-only using a package-level constant: compatible.
	e.edit("evolve.go",
		`world.NewTable[Legacy](reg, "evolve.Legacy", world.Private)`,
		`world.NewTable[Legacy](reg, "evolve.Legacy", mine)`,
	)
	e.edit(
		"evolve.go",
		"// NewGame registers the types.",
		"const mine = world.Owner\n\n// NewGame registers the types.",
	)

	shown := e.write(wiregen.Options{})
	require.Len(t, shown.Findings, 1)
	assert.Equal(t, "compatible: visibility changed: evolve.Legacy (private -> owner)", shown.Findings[0].String())
	assert.Equal(t, uint32(2), shown.Lock.Epoch)
	assert.Contains(t, e.read("world.lock"), "\nowner table evolve.Legacy = ")
	assert.Contains(t, e.read("evolve.proto"), "message Legacy {")
	assert.NotContains(t, e.read("evolve.proto"), leftOut)

	// A second visibility option is ambiguous even when the first is the zero value.
	e.edit("evolve.go",
		`world.NewTable[Legacy](reg, "evolve.Legacy", mine)`,
		`world.NewTable[Legacy](reg, "evolve.Legacy", world.Private, mine)`,
	)

	_, err = e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrSource)
	require.ErrorContains(t, err, "multiple visibility")

	e.edit("evolve.go",
		`world.NewTable[Legacy](reg, "evolve.Legacy", world.Private, mine)`,
		`world.NewTable[Legacy](reg, "evolve.Legacy", mine)`,
	)

	// A non-constant visibility variable is rejected.
	e.edit("evolve.go", "const mine = world.Owner", "var mine = world.Owner")

	_, err = e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wiregen.ErrSource)
	require.ErrorContains(t, err, "visibility")
}
