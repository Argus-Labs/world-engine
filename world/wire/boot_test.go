package wire_test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// The boot fixture: one shard as it was released, and as it is now.
type (
	Health struct {
		HP    int
		Max   int
		Regen int // added since the release
	}
	Move struct{ To Vec }
)

func releasedShard() []world.SchemaEntry {
	type Health struct {
		HP  int
		Max int
	}

	return []world.SchemaEntry{tableOf[Health]("game.Health", world.Public), commandOf[Move]("game.Move")}
}

func currentShard() []world.SchemaEntry {
	return []world.SchemaEntry{
		tableOf[Health]("game.Health", world.Public),
		commandOf[Move]("game.Move"),
		eventOf[Pair]("game.Hit"),
	}
}

// TestBootRefusesAMismatchedLock: a shard whose types are not the ones its lock pins does not
// start, and the error says what `world gen` would change.
func TestBootRefusesAMismatchedLock(t *testing.T) {
	t.Parallel()

	released := reflectCatalog(t, releasedShard()...).Lock()

	_, err := wire.Bind(currentShard(), released, wire.WithReflection())
	require.ErrorIs(t, err, wire.ErrLockMismatch)

	var mismatch *wire.MismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Equal(t, []string{"field added game.Health.Regen", "type added game.Hit"}, changes(mismatch.Findings))
	assert.Contains(t, err.Error(), "run `world gen`")

	_, err = wire.Bind(currentShard(), nil, wire.WithReflection())
	require.ErrorIs(t, err, wire.ErrLockMismatch)

	_, err = wire.BindText(currentShard(), "not a lock", wire.WithReflection())
	require.ErrorIs(t, err, wire.ErrLockSyntax)

	// Once `world gen` has run, it starts.
	lock, findings := released.Update(reflectSchema(t, currentShard()...))
	require.False(t, wire.Breaking(findings))

	catalog, err := wire.BindText(currentShard(), string(lock.Format()), wire.WithReflection())
	require.NoError(t, err)
	assert.Equal(t, lock.Hash(), catalog.SchemaHash())
	require.NoError(t, catalog.Lock().CheckLineage(released))
}

// generatedHealth is what `world gen` would emit for Health, written by hand.
func generatedHealth(fingerprint uint64) wire.Generated {
	return wire.GeneratedCodec(fingerprint,
		func(b []byte, v *Health) []byte {
			b = wire.AppendSint(b, 1, v.HP)
			b = wire.AppendSint(b, 2, v.Max)

			return wire.AppendSint(b, 3, v.Regen)
		},
		func(r *wire.Reader, v *Health) {
			for r.Next() {
				switch r.Num() {
				case 1:
					v.HP = wire.ReadSint[int](r)
				case 2:
					v.Max = wire.ReadSint[int](r)
				case 3:
					v.Regen = wire.ReadSint[int](r)
				default:
					r.Skip()
				}
			}
		},
		func(a, b *Health) bool { return *a == *b },
	)
}

// TestBindIsStrict: every registered type needs a generated codec. A shard that lacks one does
// not start, unless a test or tool opts into reflection.
func TestBindIsStrict(t *testing.T) {
	t.Parallel()

	shard := currentShard()
	lock := wire.NewLock(reflectSchema(t, shard...))

	_, err := wire.Bind(shard, lock)
	require.ErrorIs(t, err, wire.ErrMissingCodec)
	require.ErrorContains(t, err, "game.Health, game.Move, game.Hit")

	fingerprint, ok := lock.Fingerprint("game.Health")
	require.True(t, ok)

	_, err = wire.Bind(shard, lock, wire.WithCodecs(generatedHealth(fingerprint)))
	require.ErrorIs(t, err, wire.ErrMissingCodec)
	require.ErrorContains(t, err, "game.Move, game.Hit")
	require.NotContains(t, err.Error(), "game.Health")

	// A snapshotter needs no codec.
	schema, err := wire.Reflect(shard[:1], "game.Lua")
	require.NoError(t, err)

	_, err = wire.Bind(shard[:1], wire.NewLock(schema),
		wire.WithCodecs(generatedHealth(fingerprint)), wire.WithSnapshotters("game.Lua"))
	require.NoError(t, err)
}

// TestBindUsesGeneratedCodecs: a generated codec takes the place of reflection for its type, and
// writes the same bytes. One generated from another lock is refused.
func TestBindUsesGeneratedCodecs(t *testing.T) {
	t.Parallel()

	shard := currentShard()
	lock := wire.NewLock(reflectSchema(t, shard...))

	fingerprint, ok := lock.Fingerprint("game.Health")
	require.True(t, ok)

	catalog, err := wire.Bind(shard, lock, wire.WithCodecs(generatedHealth(fingerprint)), wire.WithReflection())
	require.NoError(t, err)

	generated := rowCodec[Health](t, catalog)
	assert.True(t, generated.Generated())
	assert.False(t, rowCodec[Move](t, catalog).Generated())

	reflected := rowCodec[Health](t, reflectCatalog(t, shard...))
	value := Health{HP: -3, Max: 100, Regen: 2}
	assert.Equal(t, reflected.Append(nil, unsafe.Pointer(&value)), generated.Append(nil, unsafe.Pointer(&value)))

	_, err = wire.Bind(shard, lock, wire.WithCodecs(generatedHealth(fingerprint+1)), wire.WithReflection())
	require.ErrorIs(t, err, wire.ErrStaleCodec)
	require.ErrorContains(t, err, "game.Health")

	_, err = wire.Bind(shard, lock,
		wire.WithCodecs(generatedHealth(fingerprint)), wire.WithCodecs(generatedHealth(fingerprint)),
		wire.WithReflection())
	require.ErrorIs(t, err, wire.ErrSchema)
	require.ErrorContains(t, err, "two generated codecs")
}

// TestCatalogLookups: the catalog finds every registered type by ID, name and Go type, hands out
// copies, and carries what a snapshot embeds.
func TestCatalogLookups(t *testing.T) {
	t.Parallel()

	schema, err := wire.Reflect(currentShard(), "game.Lua")
	require.NoError(t, err)

	lock := wire.NewLock(schema)
	catalog, err := wire.Bind(currentShard(), lock, wire.WithSnapshotters("game.Lua"), wire.WithReflection())
	require.NoError(t, err)

	entries := catalog.Entries()
	require.Len(t, entries, 4)
	assert.True(t, slices.IsSortedFunc(entries, func(x, y wire.Entry) int { return int(x.ID) - int(y.ID) }))

	for _, entry := range entries {
		byID, ok := catalog.ByID(entry.ID)
		require.True(t, ok)
		assert.Equal(t, entry, byID)

		byName, ok := catalog.ByName(entry.Name)
		require.True(t, ok)
		assert.Equal(t, entry, byName)

		if entry.Type == nil {
			assert.Equal(t, wire.KindSnapshotter, entry.Kind)
			continue
		}

		byType, ok := catalog.ByType(entry.Type)
		require.True(t, ok)
		assert.Equal(t, entry, byType)
	}

	health, _ := catalog.ByName("game.Health")
	assert.Equal(t, wire.KindTable, health.Kind)
	assert.Equal(t, wire.VisibilityPublic, health.Visibility)

	move, _ := catalog.ByName("game.Move")
	assert.Equal(t, wire.VisibilityPrivate, move.Visibility)

	// Lookups hand out copies.
	entries[0].Name = "changed"
	again, _ := catalog.ByID(entries[0].ID)
	assert.NotEqual(t, "changed", again.Name)

	_, ok := catalog.ByID(99)
	assert.False(t, ok)
	_, ok = catalog.ByName("game.Nothing")
	assert.False(t, ok)
	_, ok = catalog.ByType(reflect.TypeFor[int]())
	assert.False(t, ok)

	_, err = wire.CodecFor[int](catalog)
	require.ErrorIs(t, err, wire.ErrSchema)

	// What a snapshot header carries.
	assert.Equal(t, string(lock.Format()), catalog.LockText())
	assert.Equal(t, lock.Hash(), catalog.SchemaHash())
	assert.Equal(t, lock.Epoch, catalog.Epoch())
	assert.Equal(t, lock.Revision(), catalog.Revision())
	assert.Equal(t, uint64(1), catalog.RevisionNumber())
	assert.Equal(t, lock.Hash(), catalog.Lock().Hash())

	// One codec per Go type, and none for a snapshotter.
	codecs := catalog.Codecs()
	assert.Len(t, codecs, 3)

	for typ, codec := range codecs {
		entry, found := catalog.ByType(typ)
		require.True(t, found)
		assert.Same(t, entry.Codec, codec)
	}

	delete(codecs, reflect.TypeFor[Health]())
	assert.Len(t, catalog.Codecs(), 3, "the caller owns the map")
}

// TestRevisionNumberCountsRevisions: every run of `world gen` that changes the lock adds one.
func TestRevisionNumberCountsRevisions(t *testing.T) {
	t.Parallel()

	first := wire.NewLock(reflectSchema(t, releasedShard()...))
	assert.Equal(t, uint64(1), first.RevisionNumber())

	same, _ := first.Update(reflectSchema(t, releasedShard()...))
	assert.Equal(t, uint64(1), same.RevisionNumber())

	second, _ := first.Update(reflectSchema(t, currentShard()...))
	assert.Equal(t, uint64(2), second.RevisionNumber())

	parsed, err := wire.ParseLock(string(second.Format()))
	require.NoError(t, err)
	assert.Equal(t, uint64(2), parsed.RevisionNumber())
}

// TestCheckLineageTellsBreakingFromUnrelated: a lock whose history does not hold the released
// revision fails with ErrLineage; one whose history does but that gives a released number another
// meaning, which only a hand edit can do, fails with ErrBreaking.
func TestCheckLineageTellsBreakingFromUnrelated(t *testing.T) {
	t.Parallel()

	released := wire.NewLock(reflectSchema(t, releasedShard()...))
	next, _ := released.Update(reflectSchema(t, currentShard()...))

	require.NoError(t, next.CheckLineage(released))

	err := released.CheckLineage(next)
	require.ErrorIs(t, err, wire.ErrLineage)
	require.NotErrorIs(t, err, wire.ErrBreaking)

	// Narrow a released field by hand and forge a history that leads to it from the released
	// lock: the history names the released revision, but field 1 no longer means what it did.
	tampered, err := wire.ParseLock(strings.Replace(body(next), "HP sint64 = 1", "HP sint8 = 1", 1))
	require.NoError(t, err)

	parent, hash := released.Revision(), tampered.Hash()

	h := sha256.New()
	h.Write([]byte("lock revision\n"))
	h.Write(parent.ID[:])
	h.Write(binary.BigEndian.AppendUint32(nil, tampered.Epoch))
	h.Write(hash[:])

	forged, err := wire.ParseLock(fmt.Sprintf("%s\nrevision %x epoch %d schema %x\nrevision %x epoch %d schema %x\n",
		body(tampered), parent.ID, parent.Epoch, parent.SchemaHash, h.Sum(nil), tampered.Epoch, hash))
	require.NoError(t, err)
	require.Equal(t, []wire.Revision{parent, forged.Revision()}, forged.History())

	err = forged.CheckLineage(released)
	require.ErrorIs(t, err, wire.ErrBreaking)
	require.NotErrorIs(t, err, wire.ErrLineage)
	require.ErrorContains(t, err, "field 1 of game.Health was HP sint64 and is HP sint8")
}
