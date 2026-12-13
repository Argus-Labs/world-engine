package wire_test

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// The types of a small game at two points in its history. Each version lives in its own function
// so that both can use the same type names, which is what makes the wire names the same.

type bootSystem struct {
	Entities world.Entities
}

func (bootSystem) Run(world.Tick) {}

func gameV1(t *testing.T) *world.World {
	t.Helper()

	type Health struct {
		HP    int
		MaxHP int
		Armor float32
	}

	type Legacy struct {
		Note string
	}

	type Round struct {
		Number uint32
	}

	shard, err := world.New(world.Module("game",
		world.Component[Health](world.Public),
		world.Component[Legacy](world.Public),
		world.Singleton[Round](world.Public),
		world.System(bootSystem{}),
	))
	require.NoError(t, err)

	alice, err := shard.Spawn("p:alice", Health{HP: 70, MaxHP: 100, Armor: 2.5}, Legacy{Note: "old"})
	require.NoError(t, err)

	_, err = shard.Spawn("p:bob", Health{HP: 5, MaxHP: 50})
	require.NoError(t, err)

	shard.Destroy(alice)

	_, err = shard.Spawn("p:carol", Health{HP: 9, MaxHP: 9, Armor: 1})
	require.NoError(t, err)

	require.NoError(t, world.SetSingleton(shard, Round{Number: 3}))

	for range 4 {
		_, err := shard.Tick()
		require.NoError(t, err)
	}

	return shard
}

// gameV2 is gameV1 after a run of changes: Health gained Shield, lost Armor, and had HP renamed
// to Current and its fields reordered; the Legacy table is gone; a Mana table is new.
func gameV2(t *testing.T) (*world.World, func(e world.Entity) (int, int, int, bool), func() uint32) {
	t.Helper()

	type Health struct {
		Shield  int
		MaxHP   int
		Current int
	}

	type Mana struct {
		MP int
	}

	type Round struct {
		Number uint32
	}

	shard, err := world.New(world.Module("game",
		world.Component[Mana](world.Public),
		world.Component[Health](world.Public),
		world.Singleton[Round](world.Public),
		world.System(bootSystem{}),
	))
	require.NoError(t, err)

	health := func(e world.Entity) (int, int, int, bool) {
		h, ok := world.Get[Health](shard, e)
		return h.Current, h.MaxHP, h.Shield, ok
	}

	round := func() uint32 {
		r, _ := world.GetSingleton[Round](shard)
		return r.Number
	}

	return shard, health, round
}

// TestBootRefusesAMismatchedLock is the boot check: Bind succeeds only when the lock pins exactly
// the types the shard registered.
func TestBootRefusesAMismatchedLock(t *testing.T) {
	t.Parallel()

	v1 := gameV1(t)
	lockV1, _ := bindShard(t, v1)

	v2, _, _ := gameV2(t)

	// The binary was built from newer types than its lock: it must not start.
	_, err := wire.Bind(v2.Schema(), lockV1)
	require.ErrorIs(t, err, wire.ErrLockMismatch)

	var mismatch *wire.MismatchError

	require.ErrorAs(t, err, &mismatch)
	assert.ElementsMatch(t, []string{
		"field added game.Health.Shield", "field added game.Health.Current",
		"field removed game.Health.HP", "field removed game.Health.Armor",
		"type added game.Mana", "type removed game.Legacy",
	}, changes(mismatch.Findings))
	require.ErrorContains(t, err, "world gen")
	require.ErrorContains(t, err, "BREAKING: field removed: game.Health.Armor")

	// A difference that is only an addition is refused too: the lock must be the shard's own.
	schemaV2, err := wire.Reflect(v2.Schema())
	require.NoError(t, err)

	lockV2, findings := lockV1.Update(schemaV2, wire.Rename{From: "game.Health.HP", To: "Current"})
	require.True(t, wire.Breaking(findings))

	_, err = wire.Bind(v1.Schema(), lockV2)
	require.ErrorIs(t, err, wire.ErrLockMismatch, "a lock from the future")

	// No lock at all, and a lock that is not one.
	_, err = wire.Bind(v2.Schema(), nil)
	require.ErrorIs(t, err, wire.ErrLockMismatch)

	_, err = wire.BindText(v2.Schema(), "not a lock")
	require.ErrorIs(t, err, wire.ErrLockSyntax)

	// The right lock, from its text as a host embeds it.
	catalog, err := wire.BindText(v2.Schema(), string(lockV2.Format()))
	require.NoError(t, err)
	assert.Equal(t, uint32(2), catalog.Epoch())
	assert.Equal(t, lockV2.Hash(), catalog.SchemaHash())
}

// TestBindUsesGeneratedCodecs: Bind uses a generated codec in place of the reflection codec for
// its type, and refuses one that was generated from another lock.
func TestBindUsesGeneratedCodecs(t *testing.T) {
	t.Parallel()

	shard, err := world.New(world.Module("gen", world.Singleton[Pair](), world.Singleton[Leaf]()))
	require.NoError(t, err)

	lock, _ := bindShard(t, shard)

	fingerprint, ok := lock.Fingerprint("gen.Pair")
	require.True(t, ok)

	generated := func(fingerprint uint64) wire.Generated {
		return wire.GeneratedCodec(fingerprint,
			func(b []byte, v *Pair) []byte { return wire.AppendSint(wire.AppendSint(b, 1, v.X), 2, v.Y) },
			func(r *wire.Reader, v *Pair) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.X = wire.ReadSint[int32](r)
					case 2:
						v.Y = wire.ReadSint[int32](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *Pair) bool { return *a == *b },
		)
	}

	catalog, err := wire.Bind(shard.Schema(), lock, generated(fingerprint))
	require.NoError(t, err)

	pair, _ := catalog.ByName("gen.Pair")
	assert.True(t, pair.Codec.Generated())

	leaf, _ := catalog.ByName("gen.Leaf")
	assert.False(t, leaf.Codec.Generated())

	// The generated codec and the reflection codec write the same bytes.
	_, reflected := bindShard(t, shard)
	reflectedPair, _ := reflected.ByName("gen.Pair")
	value := Pair{X: -7, Y: 1 << 20}
	sameBytesf(t,
		reflectedPair.Codec.Append(nil, unsafe.Pointer(&value)), pair.Codec.Append(nil, unsafe.Pointer(&value)), "Pair")

	var decoded Pair

	require.NoError(t, pair.Codec.Decode(pair.Codec.Append(nil, unsafe.Pointer(&value)), unsafe.Pointer(&decoded)))
	assert.Equal(t, value, decoded)

	// Generated from another lock: refused.
	_, err = wire.Bind(shard.Schema(), lock, generated(fingerprint+1))
	require.ErrorIs(t, err, wire.ErrStaleCodec)
	require.ErrorContains(t, err, "gen.Pair")

	// Two codecs for one type: refused.
	_, err = wire.Bind(shard.Schema(), lock, generated(fingerprint), generated(fingerprint))
	require.Error(t, err)

	// A codec for a type the shard does not register is ignored.
	other := wire.GeneratedCodec(
		1,
		func(b []byte, _ *Grid) []byte { return b },
		func(*wire.Reader, *Grid) {},
		func(_, _ *Grid) bool { return true },
	)
	_, err = wire.Bind(shard.Schema(), lock, generated(fingerprint), other)
	require.NoError(t, err)
}

// TestSnapshotAcrossSchemaChanges: a snapshot written under an older lock loads under the lock
// updated from it, when the older lock is given. A field added since is zero, a renamed field
// keeps its value, a removed field and a removed table are dropped, and a new table is empty.
// Without the older lock, or with a lock that is not the snapshot's, it is refused.
func TestSnapshotAcrossSchemaChanges(t *testing.T) {
	t.Parallel()

	v1 := gameV1(t)
	lockV1, catalogV1 := bindShard(t, v1)

	old, err := wire.EncodeState(catalogV1, v1.View())
	require.NoError(t, err)

	v2, health, round := gameV2(t)
	schemaV2, err := wire.Reflect(v2.Schema())
	require.NoError(t, err)

	lockV2, _ := lockV1.Update(schemaV2, wire.Rename{From: "game.Health.HP", To: "Current"})
	catalogV2, err := wire.Bind(v2.Schema(), lockV2)
	require.NoError(t, err)

	// The snapshot is not this build's: refused, and the shard is never offered it.
	_, err = wire.DecodeState(catalogV2, old)
	require.ErrorIs(t, err, wire.ErrSchemaMismatch)
	require.ErrorIs(t, err, wire.ErrSnapshot)

	// Nor does it load when the lock given for it is not the one it was written under.
	_, err = wire.DecodeStateFrom(catalogV2, old, lockV2)
	require.ErrorIs(t, err, wire.ErrSchemaMismatch)

	snapshot, err := wire.DecodeStateFrom(catalogV2, old, lockV1)
	require.NoError(t, err)
	assert.False(t, snapshot.SameSchema())
	assert.Equal(t, uint32(1), snapshot.Epoch())

	require.NoError(t, v2.Load(snapshot))
	assert.Equal(t, v1.TickNum(), v2.TickNum())
	assert.Equal(t, uint32(3), round())

	// Entities keep their IDs: bob at slot 1, carol in alice's old slot with the next generation.
	bob, carol := entityAt(1, 1), entityAt(0, 2)
	require.True(t, v2.Alive(bob))
	require.True(t, v2.Alive(carol))
	assert.Equal(t, world.Identity("p:carol"), v2.Owner(carol))

	current, maxHP, shield, ok := health(bob)
	require.True(t, ok)
	assert.Equal(t, []int{5, 50, 0}, []int{current, maxHP, shield})

	current, maxHP, shield, ok = health(carol)
	require.True(t, ok)
	assert.Equal(t, []int{9, 9, 0}, []int{current, maxHP, shield})

	// The other way round is refused: an older build does not load a snapshot from a later lock.
	newer, err := wire.EncodeState(catalogV2, v2.View())
	require.NoError(t, err)

	_, err = wire.DecodeState(catalogV1, newer)
	require.ErrorIs(t, err, wire.ErrSchemaMismatch)

	_, err = wire.DecodeStateFrom(catalogV1, newer, lockV2)
	require.ErrorIs(t, err, wire.ErrSchemaMismatch)
	require.ErrorContains(t, err, "epoch")
}

// TestDecodeStateRefusesAnotherSchema: a snapshot loads only into a shard bound to the lock it
// was written under. The shards here differ in ways the core cannot see from the bytes: the rows
// of one decode without error as rows of the other.
func TestDecodeStateRefusesAnotherSchema(t *testing.T) {
	t.Parallel()

	type Wallet struct {
		Gold  int64
		Gems  int64
		Owner string
	}

	type Purse struct {
		Gems  int64
		Gold  int64
		Owner string
	}

	type Score struct {
		Points int64
		Kills  int64
		Name   string
	}

	shardOf := func(module string, option world.Part, row any) (*world.World, *wire.Lock, *wire.Catalog) {
		shard, err := world.New(world.Module(module, option))
		require.NoError(t, err)

		_, err = shard.Spawn("p:alice", row)
		require.NoError(t, err)

		lock, catalog := bindShard(t, shard)

		return shard, lock, catalog
	}

	bank, bankLock, bankCatalog := shardOf(
		"bank",
		world.Component[Wallet](),
		Wallet{Gold: 7, Gems: 2, Owner: "alice"},
	)
	written, err := wire.EncodeState(bankCatalog, bank.View())
	require.NoError(t, err)

	// The same lock: loads, whichever shard of that schema it is.
	twin, _, twinCatalog := shardOf("bank", world.Component[Wallet](), Wallet{})
	snapshot, err := wire.DecodeState(twinCatalog, written)
	require.NoError(t, err)
	assert.True(t, snapshot.SameSchema())
	require.NoError(t, twin.Load(snapshot))
	assert.Equal(t, bank.Digest(), twin.Digest())

	type Ledger struct {
		Gold  float64
		Gems  int64
		Owner string
	}

	type Pouch struct {
		Gold  int64
		Owner string
	}

	others := map[string]struct {
		module string
		option world.Part
		// renamed is set when the lock is one that rename notes alone could have led to.
		renamed bool
	}{
		// The same shape under other names: type ID 1 with fields 1, 2 and 3 of the same types.
		"other names":  {"bank", world.Component[Score](), true},
		"other module": {"vault", world.Component[Wallet](), true},
		// The same names with the first two fields the other way round, as a first lock numbers them.
		"other numbers":     {"bank", world.Component[Purse](), true},
		"other kind":        {"bank", world.Event[Wallet](), false},
		"other field type":  {"bank", world.Component[Ledger](), false},
		"other field count": {"bank", world.Component[Pouch](), false},
	}
	for name, other := range others {
		shard, err := world.New(world.Module(other.module, other.option))
		require.NoError(t, err, name)

		lock, catalog := bindShard(t, shard)
		before := shard.Digest()

		_, err = wire.DecodeState(catalog, written)
		require.ErrorIs(t, err, wire.ErrSchemaMismatch, name)
		require.ErrorIs(t, err, wire.ErrSnapshot, name)

		// This shard's own lock is not the one the snapshot names.
		_, err = wire.DecodeStateFrom(catalog, written, lock)
		require.ErrorIs(t, err, wire.ErrSchemaMismatch, name)

		// Naming the lock it was written under helps only when this shard's lock could descend
		// from it. Numbers carry the meaning and names do not, so a lock that differs by names
		// alone is what rename notes would have produced, and the caller who passes the older
		// lock is saying that is what happened.
		_, err = wire.DecodeStateFrom(catalog, written, bankLock)
		if other.renamed {
			require.NoError(t, err, name)
		} else {
			require.ErrorIs(t, err, wire.ErrSchemaMismatch, name)
		}

		assert.Equal(t, before, shard.Digest(), name)
	}
}

func entityAt(index, generation uint32) world.Entity {
	return world.Entity(uint64(index)<<32 | uint64(generation))
}

// TestCompatibleChangesKeepDataReadable checks what "compatible" promises, in bytes: after fields
// are added, reordered and renamed with a note, the new code reads what the old code wrote and
// the old code reads what the new code writes.
func TestCompatibleChangesKeepDataReadable(t *testing.T) {
	t.Parallel()

	r := testutils.NewRand(t)
	fill := &filler{r: r}

	for run := range 60 {
		// Pool types only: an anonymous struct is named after its field, so renaming the field
		// would rename the struct.
		oldFields := make([]reflect.StructField, 2+r.IntN(6))
		for i := range oldFields {
			oldFields[i] = reflect.StructField{Name: fmt.Sprintf("F%d", i), Type: randomFieldType(r, "", 0)}
		}

		newFields := slices.Clone(oldFields)
		renamed := r.IntN(len(newFields))
		newFields[renamed].Name = "Renamed"

		for i := range 1 + r.IntN(4) {
			newFields = append(
				newFields,
				reflect.StructField{Name: fmt.Sprintf("Added%d", i), Type: randomFieldType(r, "", 0)},
			)
		}

		r.Shuffle(len(newFields), func(i, j int) { newFields[i], newFields[j] = newFields[j], newFields[i] })

		oldType, newType := reflect.StructOf(oldFields), reflect.StructOf(newFields)
		oldEntries := []world.SchemaEntry{{Name: "evo.T", Kind: world.KindComponent, Type: oldType}}
		newEntries := []world.SchemaEntry{{Name: "evo.T", Kind: world.KindComponent, Type: newType}}

		oldSchema, err := wire.ReflectAnonymous(oldEntries)
		require.NoError(t, err)

		newSchema, err := wire.ReflectAnonymous(newEntries)
		require.NoError(t, err)

		oldLock := wire.NewLock(oldSchema)
		newLock, findings := oldLock.Update(
			newSchema,
			wire.Rename{From: "evo.T." + oldFields[renamed].Name, To: "Renamed"},
		)
		require.False(t, wire.Breaking(findings), "run %d: %v", run, findings)
		require.Equal(t, oldLock.Epoch, newLock.Epoch)

		oldCatalog, err := wire.BindAnonymous(oldEntries, oldLock)
		require.NoError(t, err)

		newCatalog, err := wire.BindAnonymous(newEntries, newLock)
		require.NoError(t, err)

		oldCodec, newCodec := oldCatalog.Entries()[0].Codec, newCatalog.Entries()[0].Codec

		for range 20 {
			written := reflect.New(oldType)
			fill.fill(written.Elem())
			oldBytes := oldCodec.Append(nil, written.UnsafePointer())

			// New code reads old bytes: every old field arrives, every added field is zero.
			upgraded := reflect.New(newType)
			require.NoError(t, newCodec.Decode(oldBytes, upgraded.UnsafePointer()))

			for i := range newType.NumField() {
				if name := newType.Field(i).Name; len(name) > 5 && name[:5] == "Added" {
					require.True(t, upgraded.Elem().Field(i).IsZero(), "run %d: %s is not zero", run, name)
				}
			}

			// Nothing was added, so the new code writes the same bytes back.
			sameBytesf(
				t,
				oldBytes,
				newCodec.Append(nil, upgraded.UnsafePointer()),
				"run %d: old bytes through new code",
				run,
			)

			// Old code reads new bytes: it skips what it does not know.
			fill.fill(upgraded.Elem())
			newBytes := newCodec.Append(nil, upgraded.UnsafePointer())

			downgraded := reflect.New(oldType)
			require.NoError(t, oldCodec.Decode(newBytes, downgraded.UnsafePointer()))

			// What the old code should see: the new value's fields, under their old names.
			expected := reflect.New(oldType)

			for i := range oldType.NumField() {
				name := oldType.Field(i).Name
				if i == renamed {
					name = "Renamed"
				}

				expected.Elem().Field(i).Set(upgraded.Elem().FieldByName(name))
			}

			require.True(t, oldCodec.Equal(expected.UnsafePointer(), downgraded.UnsafePointer()),
				"run %d: a field changed on the way to the old code", run)
		}
	}
}

func TestCatalogLookupsReturnIndependentMetadata(t *testing.T) {
	t.Parallel()

	c := kitchenFixture(t).generated
	all := c.Entries()
	require.NotEmpty(t, all)
	original := all[0]
	all[0] = wire.Entry{}

	byName, ok := c.ByName(original.Name)
	require.True(t, ok)
	require.Equal(t, original, byName)
	byName.Name = "edited"

	byID, ok := c.ByID(original.ID)
	require.True(t, ok)
	require.Equal(t, original, byID)
	byID.ID = 0

	byType, ok := c.ByType(original.Type)
	require.True(t, ok)
	require.Equal(t, original, byType)
	byType.Codec = nil

	assert.Equal(t, original, c.Entries()[0])
}
