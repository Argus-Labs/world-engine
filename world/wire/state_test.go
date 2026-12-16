package wire_test

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/tests/fixtures/combat"
	"github.com/argus-labs/world-engine/tests/fixtures/kitchen"
	"github.com/argus-labs/world-engine/tests/fixtures/kitchen/pantry"
	"github.com/argus-labs/world-engine/tests/testutil"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// bindShard pins a shard's schema with a first lock and binds the reflection codecs to it.
func bindShard(tb testing.TB, shard *world.World) (*wire.Lock, *wire.Catalog) {
	tb.Helper()

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(tb, err)

	lock := wire.NewLock(schema)

	catalog, err := wire.Bind(shard.Schema(), lock)
	require.NoError(tb, err)

	return lock, catalog
}

// TestSnapshotRestoreDigestCombat is the snapshot exit criterion. It runs the combat simulation
// and, at several random ticks, encodes the state, decodes it and loads it into a fresh shard. The
// restored shard must have the same digest at that tick and on each of the following 200 ticks,
// given the same inputs: restoring is invisible.
//
// Each player has a child entity. The health intent queue and both referee queues hold items
// between ticks. The match ends twice. One snapshot is taken immediately after a reset, when
// the Init systems are due.
//
// It runs once with the codecs built from reflection, and once under the checked-in combat lock
// extended with the referee's types: combat's types then have their generated codecs, which is
// what a host runs, and the referee's five are coded by reflection.
func TestSnapshotRestoreDigestCombat(t *testing.T) {
	t.Parallel()

	t.Run("reflection", func(t *testing.T) {
		t.Parallel()

		_, catalog := bindShard(t, newRefereedShard(t).shard)
		snapshotRestoreDigest(t, catalog)
	})

	t.Run("generated", func(t *testing.T) {
		t.Parallel()

		snapshotRestoreDigest(t, refereedCatalog(t))
	})
}

// snapshotSeen counts what the snapshots of a run held, so that the test can tell it tested what
// it says it does.
type snapshotSeen struct {
	children, intents, tickets, ledger, initPending, resetsFollowed int
}

func (seen *snapshotSeen) look(view world.StateView) {
	for i := range view.EntitySlots() {
		if !view.EntitySlot(i).Parent.IsZero() {
			seen.children++
		}
	}

	for name, count := range map[string]*int{
		"combat.HealthIntent": &seen.intents, "referee.Ticket": &seen.tickets, "referee.LedgerLine": &seen.ledger,
	} {
		if queue, ok := view.QueueByName(name); ok {
			*count += queue.Len()
		}
	}

	if view.InitPending() {
		seen.initPending++
	}
}

func snapshotRestoreDigest(t *testing.T, catalog *wire.Catalog) {
	t.Helper()

	const (
		restores = 8
		horizon  = 400
		follow   = 200
	)

	r := testutil.NewRand(t)
	sim := newCombatSimOn(t, r, newRefereedShard(t))

	// The match ends once within the horizon and once after it, so that shards restored early and
	// late both live through a reset. One snapshot is taken right after the first reset, while the
	// ledger still holds its line, and one shortly before it.
	firstEnd := 60 + r.IntN(horizon-60)
	if firstEnd%ledgerEvery == 0 {
		firstEnd++
	}

	sim.endAt = map[int]bool{firstEnd: true, horizon + 20 + r.IntN(follow-40): true}

	restoreAt := map[int]bool{firstEnd: true, firstEnd - 1 - r.IntN(50): true}

	// One snapshot is taken on a tick the clerk does not clear the tickets on.
	for between := firstEnd; between == firstEnd || between == firstEnd+1; {
		between = refereeBatch*r.IntN(horizon/refereeBatch) + 1
		restoreAt[between] = true
	}

	for len(restoreAt) < restores {
		restoreAt[1+r.IntN(horizon)] = true
	}

	// Every snapshot of a run in progress holds queued health intents.
	sim.leaveAt = restoreAt

	type follower struct {
		*combatShard

		from, left int
	}

	var (
		followers []*follower
		checked   int
		seen      snapshotSeen
	)

	for tick := 1; tick <= horizon+follow; tick++ {
		plan, result := sim.step(t)
		require.Equal(t, sim.endAt[tick], result.Changes.Reset, "tick %d", tick)

		// The intents a plan leaves queued after its tick are state too, and move the digest on.
		if len(plan.intents) == 0 {
			require.Equal(t, sim.shard.Digest(), result.Digest)
		}

		if result.Changes.Reset {
			seen.resetsFollowed += len(followers)
		}

		kept := followers[:0]

		for _, f := range followers {
			spawned, restored := f.apply(t, plan)
			require.Equal(t, result.Digest, restored.Digest,
				"restored at tick %d, diverged at tick %d (%d ticks later)", f.from, tick, tick-f.from)
			require.Equal(t, sim.shard.Digest(), f.shard.Digest(),
				"restored at tick %d, diverged after tick %d (%d ticks later)", f.from, tick, tick-f.from)
			require.Len(t, spawned, len(plan.spawns))

			checked++

			if f.left--; f.left > 0 {
				kept = append(kept, f)
				continue
			}

			// At the end of the run the two shards still encode to the same bytes.
			want, err := wire.EncodeState(catalog, sim.shard.View())
			require.NoError(t, err)

			got, err := wire.EncodeState(catalog, f.shard.View())
			require.NoError(t, err)
			sameBytesf(t, want, got, "restored at tick %d: state after %d more ticks", f.from, follow)
			require.Equal(t, sim.shard.RecomputeDigest(), f.shard.RecomputeDigest())
		}

		followers = kept

		if !restoreAt[tick] {
			continue
		}

		seen.look(sim.shard.View())

		encoded, err := wire.EncodeState(catalog, sim.shard.View())
		require.NoError(t, err)

		snapshot, err := wire.DecodeState(catalog, encoded)
		require.NoError(t, err)
		require.True(t, snapshot.SameSchema())

		fresh := newRefereedShard(t)
		require.NoError(t, fresh.shard.Load(snapshot))
		require.Equal(t, sim.shard.TickNum(), fresh.shard.TickNum())
		require.Equal(t, sim.shard.RecomputeDigest(), fresh.shard.Digest(),
			"digest right after restoring at tick %d", tick)
		require.Equal(t, fresh.shard.Digest(), fresh.shard.RecomputeDigest())
		require.Equal(t, sim.shard.View().InitPending(), fresh.shard.View().InitPending())
		require.Equal(t, sim.shard.View().SpawnSeq(), fresh.shard.View().SpawnSeq())

		// The restored shard writes the snapshot it was loaded from.
		again, err := wire.EncodeState(catalog, fresh.shard.View())
		require.NoError(t, err)
		sameBytesf(t, encoded, again, "restored at tick %d: the restored state", tick)

		followers = append(followers, &follower{combatShard: fresh, from: tick, left: follow})
	}

	require.Empty(t, followers)
	require.Equal(t, restores*follow, checked)

	// The snapshots held what the test is about.
	assert.Positive(t, seen.children, "no snapshot held a child entity")
	assert.Positive(t, seen.intents, "no snapshot held a queued health intent")
	assert.Positive(t, seen.tickets, "no snapshot held a queued ticket")
	assert.Positive(t, seen.ledger, "no snapshot held a ledger line, which outlives a reset")
	assert.Positive(t, seen.initPending, "no snapshot was taken with the Init systems due")
	assert.Positive(t, seen.resetsFollowed, "no restored shard lived through a reset")

	t.Logf("%d restores, %d ticks compared, final state: %d entity slots, %d free; the snapshots held %d children, "+
		"%d health intents, %d tickets and %d ledger lines; %d taken with Init due; %d restored shards lived "+
		"through a reset", restores, checked, sim.shard.View().EntitySlots(), len(sim.shard.View().FreeList()),
		seen.children, seen.intents, seen.tickets, seen.ledger, seen.initPending, seen.resetsFollowed)
}

// TestSnapshotIsTheSnapshotMessage: the bytes EncodeState writes by hand are a
// worldengine.world.v2.Snapshot, in the form stock protobuf writes it.
func TestSnapshotIsTheSnapshotMessage(t *testing.T) {
	t.Parallel()

	// Eighty steps, and more for the seeds whose first eighty destroy nothing: the free list is
	// one of the columns compared below.
	sim := newCombatSim(t, testutil.NewRand(t))
	for steps := 0; steps < 80 || len(sim.shard.View().FreeList()) == 0; steps++ {
		sim.step(t)
	}

	for range 3 {
		require.NoError(t, world.PushQueue(sim.shard, combat.HealthIntent{Player: sim.players[1], DeltaHP: 2}))
	}

	lock, catalog := bindShard(t, sim.shard)
	view := sim.shard.View()

	encoded, err := wire.EncodeState(catalog, view)
	require.NoError(t, err)

	var msg worldv2.Snapshot

	require.NoError(t, proto.Unmarshal(encoded, &msg))
	require.Empty(t, msg.ProtoReflect().GetUnknown())

	again, err := proto.MarshalOptions{Deterministic: true}.Marshal(&msg)
	require.NoError(t, err)
	sameBytesf(t, encoded, again, "protobuf-go writes the snapshot differently")

	hash := lock.Hash()

	assert.Equal(t, uint32(1), msg.GetHeader().GetFormat())
	assert.Equal(t, lock.Epoch, msg.GetHeader().GetProtocolEpoch())
	assert.Equal(t, hash[:], msg.GetHeader().GetSchemaHash())
	assert.Equal(t, uint64(view.Tick()), msg.GetHeader().GetTick())

	store := msg.GetEntities()
	require.Len(t, store.GetGenerations(), view.EntitySlots())
	require.Len(t, store.GetStates(), view.EntitySlots())
	require.Len(t, store.GetOwnerRefs(), view.EntitySlots())
	require.Len(t, store.GetParentIndexes(), view.EntitySlots())
	require.Len(t, store.GetParentGenerations(), view.EntitySlots())
	require.Len(t, store.GetSpawnSeqs(), view.EntitySlots())
	assert.Equal(t, view.FreeList(), store.GetFree())
	assert.NotEmpty(t, store.GetFree(), "the simulation should have freed slots")
	assert.Equal(t, view.SpawnSeq(), store.GetSpawnSeq())
	assert.Positive(t, store.GetSpawnSeq())
	assert.Equal(t, view.InitPending(), msg.GetInitPending())

	children := 0

	for i := range view.EntitySlots() {
		slot := view.EntitySlot(i)
		assert.Equal(t, slot.Generation, store.GetGenerations()[i])
		assert.Equal(t, slot.Alive, store.GetStates()[i] == worldv2.SlotState_SLOT_STATE_ALIVE)

		var owner string
		if ref := store.GetOwnerRefs()[i]; ref > 0 {
			owner = store.GetOwners()[ref-1]
		}

		assert.Equal(t, string(slot.Owner), owner)
		assert.Equal(t, slot.Parent.Index(), store.GetParentIndexes()[i])
		assert.Equal(t, slot.Parent.Generation(), store.GetParentGenerations()[i])
		assert.Equal(t, slot.Seq, store.GetSpawnSeqs()[i])

		if !slot.Parent.IsZero() {
			children++
		}
	}

	assert.Positive(t, children, "each player has a child with a position")

	// Queues are in type-ID order and hold their items front first.
	require.Len(t, msg.GetQueues(), 1)

	for _, queue := range msg.GetQueues() {
		entry, ok := catalog.ByID(queue.GetTypeId())
		require.True(t, ok)

		queueView, ok := view.QueueByName(entry.Name)
		require.True(t, ok)
		require.Len(t, queue.GetItems(), queueView.Len())
		require.GreaterOrEqual(t, queueView.Len(), 3)

		for i, item := range queue.GetItems() {
			assert.Equal(t, entry.Codec.Append(nil, queueView.Item(i)), item)
		}
	}

	// Tables are in type-ID order and hold their rows in dense order.
	rows := 0
	lastID := uint32(0)

	for _, table := range msg.GetTables() {
		require.Greater(t, table.GetTypeId(), lastID)
		lastID = table.GetTypeId()

		entry, ok := catalog.ByID(table.GetTypeId())
		require.True(t, ok)

		tableView, ok := view.TableByName(entry.Name)
		require.True(t, ok)
		require.Len(t, table.GetRows(), tableView.Len())

		for i, e := range tableView.Entities() {
			assert.Equal(t, e.Index(), table.GetIndexes()[i])
			assert.Equal(t, e.Generation(), table.GetGenerations()[i])
		}

		rows += tableView.Len()
	}

	assert.Positive(t, rows)
	assert.Len(t, msg.GetSingletons(), view.Singletons())
}

// TestSnapshotOfAnEmptyShard: a shard that has not ticked snapshots and restores too.
func TestSnapshotOfAnEmptyShard(t *testing.T) {
	t.Parallel()

	empty := newCombatShard(t)
	_, catalog := bindShard(t, empty.shard)

	encoded, err := wire.EncodeState(catalog, empty.shard.View())
	require.NoError(t, err)

	snapshot, err := wire.DecodeState(catalog, encoded)
	require.NoError(t, err)

	other := newCombatSim(t, testutil.NewRand(t))
	for range 10 {
		other.step(t)
	}

	require.NoError(t, other.shard.Load(snapshot))
	assert.Equal(t, empty.shard.Digest(), other.shard.Digest())
	assert.Zero(t, other.shard.TickNum())
}

// TestSnapshotRejectsMalformed: bytes that are not a loadable snapshot give an error from
// DecodeState or from Load, and Load leaves the shard as it was.
func TestSnapshotRejectsMalformed(t *testing.T) {
	t.Parallel()

	sim := newCombatSim(t, testutil.NewRand(t))
	for len(sim.shard.View().FreeList()) < 2 {
		sim.step(t)
	}

	for range 2 {
		require.NoError(t, world.PushQueue(sim.shard, combat.HealthIntent{Player: sim.players[0], DeltaHP: -1}))
	}

	_, catalog := bindShard(t, sim.shard)

	encoded, err := wire.EncodeState(catalog, sim.shard.View())
	require.NoError(t, err)

	var good worldv2.Snapshot

	require.NoError(t, proto.Unmarshal(encoded, &good))
	require.GreaterOrEqual(t, len(good.GetTables()[0].GetRows()), 2)
	require.Len(t, good.GetQueues(), 1)
	require.GreaterOrEqual(t, len(good.GetQueues()[0].GetItems()), 2)

	// A slot that holds a child: each player has a child with a position.
	child := slices.IndexFunc(good.GetEntities().GetParentGenerations(), func(g uint32) bool { return g != 0 })
	require.GreaterOrEqual(t, child, 0)

	const noSuchType = 9999

	// mutate returns the snapshot with one thing changed, encoded again.
	mutate := func(change func(msg *worldv2.Snapshot)) []byte {
		msg, ok := proto.Clone(&good).(*worldv2.Snapshot)
		require.True(t, ok)
		change(msg)

		out, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
		require.NoError(t, err)

		return out
	}

	// Cut inside a field. Half the bytes can end exactly between two fields, and that is a shorter
	// snapshot, not a broken one: nothing in the message says how long it should be. The journal's
	// checksum over a stored snapshot is what catches a cut like that.
	cut := len(encoded) / 2
	for cut > 0 && proto.Unmarshal(encoded[:cut], &worldv2.Snapshot{}) == nil {
		cut--
	}

	require.Positive(t, cut)

	decodeErrors := map[string][]byte{
		"empty":          nil,
		"truncated":      encoded[:cut],
		"no header":      mutate(func(m *worldv2.Snapshot) { m.Header = nil }),
		"unknown format": mutate(func(m *worldv2.Snapshot) { m.Header.Format = 2 }),
		"another epoch":  mutate(func(m *worldv2.Snapshot) { m.Header.ProtocolEpoch = 9 }),
		"another schema": mutate(func(m *worldv2.Snapshot) { m.Header.SchemaHash[5] ^= 1 }),
		"no schema hash": mutate(func(m *worldv2.Snapshot) { m.Header.SchemaHash = nil }),
		"short column":   mutate(func(m *worldv2.Snapshot) { m.Entities.States = m.GetEntities().GetStates()[1:] }),
		"unknown state":  mutate(func(m *worldv2.Snapshot) { m.Entities.States[0] = 7 }),
		"owner past end": mutate(func(m *worldv2.Snapshot) { m.Entities.OwnerRefs[0] = 999 }),
		"row without key": mutate(
			func(m *worldv2.Snapshot) { m.Tables[0].Indexes = m.GetTables()[0].GetIndexes()[1:] },
		),
		"short parent column": mutate(func(m *worldv2.Snapshot) {
			m.Entities.ParentIndexes = m.GetEntities().GetParentIndexes()[1:]
			m.Entities.ParentGenerations = m.GetEntities().GetParentGenerations()[1:]
		}),
		"one parent column": mutate(func(m *worldv2.Snapshot) { m.Entities.ParentGenerations = nil }),
		"short spawn numbers": mutate(
			func(m *worldv2.Snapshot) { m.Entities.SpawnSeqs = m.GetEntities().GetSpawnSeqs()[1:] },
		),
		"table of an unknown type": mutate(func(m *worldv2.Snapshot) { m.Tables[0].TypeId = noSuchType }),
		"table with a singleton's ID": mutate(func(m *worldv2.Snapshot) {
			m.Tables[0].TypeId = m.GetSingletons()[0].GetTypeId()
		}),
		"singleton of an unknown type": mutate(func(m *worldv2.Snapshot) { m.Singletons[0].TypeId = noSuchType }),
		"queue of an unknown type":     mutate(func(m *worldv2.Snapshot) { m.Queues[0].TypeId = noSuchType }),
		"queue with a table's ID": mutate(func(m *worldv2.Snapshot) {
			m.Queues[0].TypeId = m.GetTables()[0].GetTypeId()
		}),
	}
	for name, input := range decodeErrors {
		_, err := wire.DecodeState(catalog, input)
		require.ErrorIs(t, err, wire.ErrSnapshot, name)
	}

	// What DecodeState cannot see is found by Load. Bytes that do not decode are the snapshot's
	// fault, and the error says where they are. A state that decodes but cannot be is the core's to
	// refuse. Neither is a panic, which Load would report without saying what was wrong.
	type loadError struct {
		input []byte
		want  error
		says  string
	}

	loadErrors := map[string]loadError{
		"free list repeats a slot": {input: mutate(func(m *worldv2.Snapshot) {
			m.Entities.Free[0] = m.GetEntities().GetFree()[len(m.GetEntities().GetFree())-1]
		}), want: world.ErrInvalidState, says: "free list"},
		"free list drops a slot": {input: mutate(
			func(m *worldv2.Snapshot) { m.Entities.Free = m.GetEntities().GetFree()[1:] },
		), want: world.ErrInvalidState, says: "free list"},
		"generation zero": {input: mutate(
			func(m *worldv2.Snapshot) { m.Entities.Generations[0] = 0 },
		), want: world.ErrInvalidState, says: "slot 0"},
		"row of a dead entity": {input: mutate(func(m *worldv2.Snapshot) {
			m.Tables[0].Generations[0] += 5
		}), want: world.ErrInvalidState, says: "not alive"},
		"two rows for one entity": {input: mutate(func(m *worldv2.Snapshot) {
			table := m.GetTables()[0]
			table.Indexes[1], table.Generations[1] = table.GetIndexes()[0], table.GetGenerations()[0]
		}), want: world.ErrInvalidState, says: "two rows"},
		"parent that is not alive": {input: mutate(
			func(m *worldv2.Snapshot) { m.Entities.ParentGenerations[child] += 5 },
		), want: world.ErrInvalidState, says: "parent"},
		"spawn counter behind the spawn numbers": {input: mutate(
			func(m *worldv2.Snapshot) { m.Entities.SpawnSeq = 1 },
		), want: world.ErrInvalidState, says: "spawn"},
		"row that is not protobuf": {input: mutate(
			func(m *worldv2.Snapshot) { m.Tables[0].Rows[0] = []byte{0xff} },
		), want: wire.ErrSnapshot, says: ", row 0 ("},
		"queue item that is not protobuf": {input: mutate(
			func(m *worldv2.Snapshot) { m.Queues[0].Items[1] = []byte{0xff} },
		), want: wire.ErrSnapshot, says: "queue combat.HealthIntent, item 1"},
		"singleton that is not protobuf": {input: mutate(
			func(m *worldv2.Snapshot) { m.Singletons[0].Value = []byte{0xff} },
		), want: wire.ErrSnapshot, says: "singleton combat."},
	}
	for name, c := range loadErrors {
		snapshot, err := wire.DecodeState(catalog, c.input)
		require.NoError(t, err, name)

		before := sim.shard.Digest()

		err = sim.shard.Load(snapshot)
		require.ErrorIs(t, err, c.want, name)
		require.ErrorContains(t, err, c.says, name)
		assert.NotContains(t, err.Error(), "panicked", name)
		assert.Equal(t, before, sim.shard.Digest(), "%s: a failed Load must leave the shard unchanged", name)
		assert.Equal(t, before, sim.shard.RecomputeDigest(), name)
	}
}

// TestEncodeStateNeedsItsOwnCatalog: a catalog bound to another shard's types is refused.
func TestEncodeStateNeedsItsOwnCatalog(t *testing.T) {
	t.Parallel()

	other, err := world.New(world.Module("other", world.Singleton[Pair]()))
	require.NoError(t, err)

	_, catalog := bindShard(t, other)

	_, err = wire.EncodeState(catalog, newCombatShard(t).shard.View())
	require.ErrorIs(t, err, wire.ErrNotBound)
}

// TestRestoreKeepsTheDigestOfFloats: a restored shard has the digest of the shard the snapshot
// was taken from when the state holds the floats that are easy to get wrong. Negative zero is
// written and comes back as negative zero. A NaN comes back as the canonical NaN, which is the
// same value to a core that hashes every NaN alike.
func TestRestoreKeepsTheDigestOfFloats(t *testing.T) {
	t.Parallel()

	fx := kitchenFixture(t)

	build := func(heat kitchen.Heat, best kitchen.Vec, ratios ...kitchen.Ratio) *world.World {
		shard, err := world.NewWithOptions(world.Options{}, kitchen.Module(), pantry.Module())
		require.NoError(t, err)

		_, err = shard.Spawn("p:alice",
			kitchen.Scalars{F32: float32(heat), F64: best.X, Heat: heat},
			kitchen.Shapes{Vec: best, Heats: [3]kitchen.Heat{heat, 1, heat}, Ratios: world.ListOf(ratios...)},
		)
		require.NoError(t, err)
		require.NoError(t, world.SetSingleton(shard, heat))
		require.NoError(t, world.SetSingleton(shard, kitchen.Round{Best: best}))

		return shard
	}

	restore := func(from *world.World) *world.World {
		encoded, err := wire.EncodeState(fx.generated, from.View())
		require.NoError(t, err)

		snapshot, err := wire.DecodeState(fx.generated, encoded)
		require.NoError(t, err)

		fresh, err := world.NewWithOptions(world.Options{}, kitchen.Module(), pantry.Module())
		require.NoError(t, err)
		require.NoError(t, fresh.Load(snapshot))

		again, err := wire.EncodeState(fx.generated, fresh.View())
		require.NoError(t, err)
		sameBytesf(t, encoded, again, "the restored state encodes differently")

		return fresh
	}

	negZero := math.Copysign(0, -1)

	// Negative zero: distinct from zero in the digest, and restored as itself.
	zeros := build(kitchen.Heat(negZero), kitchen.Vec{X: negZero, Y: negZero}, kitchen.Ratio(negZero), 0)
	plain := build(0, kitchen.Vec{}, 0, 0)
	require.NotEqual(t, plain.Digest(), zeros.Digest(), "the core tells negative zero from zero")

	restored := restore(zeros)
	require.Equal(t, zeros.Digest(), restored.Digest())
	require.Equal(t, restored.Digest(), restored.RecomputeDigest())

	heat, ok := world.GetSingleton[kitchen.Heat](restored)
	require.True(t, ok)
	assert.True(t, math.Signbit(float64(heat)))

	// NaN: two shards that differ only in which NaN they hold.
	quiet := math.Float64frombits(wire.CanonicalNaN64)
	loud := math.Float64frombits(0xfff0000000000abc)

	canonical := build(kitchen.Heat(quiet), kitchen.Vec{X: quiet}, kitchen.Ratio(quiet))
	other := build(kitchen.Heat(loud), kitchen.Vec{X: loud}, kitchen.Ratio(math.Float32frombits(0xffc12345)))

	// A state of canonical NaNs restores to the same digest whatever the core does with payloads.
	require.Equal(t, canonical.Digest(), restore(canonical).Digest())

	// A state of other NaNs restores to the canonical state.
	restoredOther := restore(other)
	require.Equal(t, canonical.Digest(), restoredOther.Digest())

	// The core hashes every NaN alike, so the shard that held other NaNs had that digest all along:
	// restoring it changed nothing the digest can see.
	require.Equal(t, canonical.Digest(), other.Digest(), "the core tells one NaN from another")
	require.Equal(t, other.Digest(), restoredOther.Digest())
	require.Equal(t, restoredOther.Digest(), restoredOther.RecomputeDigest())
}

func TestDecodeStateFromNilLock(t *testing.T) {
	t.Parallel()

	shard, err := world.NewWithOptions(world.Options{}, combat.Module())
	require.NoError(t, err)

	_, catalog := bindShard(t, shard)

	encoded, err := wire.EncodeState(catalog, shard.View())
	require.NoError(t, err)

	_, err = wire.DecodeStateFrom(catalog, encoded, nil)
	require.ErrorIs(t, err, wire.ErrSnapshot)
	require.ErrorIs(t, err, wire.ErrSchemaMismatch)
}

func TestDecodeStateRejectsDuplicateHeaderAndEntityStore(t *testing.T) {
	t.Parallel()

	shard, err := world.NewWithOptions(world.Options{}, combat.Module())
	require.NoError(t, err)

	_, catalog := bindShard(t, shard)

	encoded, err := wire.EncodeState(catalog, shard.View())
	require.NoError(t, err)

	// Extract the raw header (field 1) and entity store (field 2) fields from a valid snapshot.
	var headerField, storeField []byte

	rest := encoded
	for len(rest) > 0 {
		num, typ, tagLen := protowire.ConsumeTag(rest)
		require.Positive(t, tagLen)

		valLen := protowire.ConsumeFieldValue(num, typ, rest[tagLen:])
		require.GreaterOrEqual(t, valLen, 0)

		raw := rest[:tagLen+valLen]
		rest = rest[tagLen+valLen:]

		switch int(num) {
		case 1:
			headerField = raw
		case 2:
			storeField = raw
		}
	}

	require.NotEmpty(t, headerField)
	require.NotEmpty(t, storeField)

	dupHeader := append(slices.Clone(encoded), headerField...)
	_, err = wire.DecodeState(catalog, dupHeader)
	require.ErrorIs(t, err, wire.ErrSnapshot)
	require.ErrorContains(t, err, "more than one header")

	dupStore := append(slices.Clone(encoded), storeField...)
	_, err = wire.DecodeState(catalog, dupStore)
	require.ErrorIs(t, err, wire.ErrSnapshot)
	require.ErrorContains(t, err, "more than one entity store")
}
