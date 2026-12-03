package cardinal

import (
	"context"
	"math"
	"math/bits"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/telemetry/trace"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/kelindar/bitmap"
	"github.com/rotisserie/eris"
	"google.golang.org/protobuf/proto"
)

// labelBeforeTickZero labels a snapshot of state from before tick 0 completes, such as the state a
// debug Reset leaves. A label names the last completed tick and restore adds 1, so this label (0-1
// as a uint64) restores to height 0.
const labelBeforeTickZero uint64 = math.MaxUint64

// Snapshot encodes the world's current ECS state, tick metadata and command-ID memory into the standard snapshot
// envelope format used by snapshot storage. Pass the returned bytes to World.Restore to restore
// into the same or another world with matching registered components.
// Like Tick, it must run on the goroutine that ticks the world (or while no tick is running):
// world state is not safe for concurrent use.
func (w *World) Snapshot() ([]byte, error) {
	state, err := w.state.toProto()
	if err != nil {
		return nil, eris.Wrap(err, "failed to serialize world state")
	}

	label := labelBeforeTickZero
	if w.currentTick.height > 0 {
		label = w.currentTick.height - 1
	}

	data, err := snapshot.Encode(label, w.currentTick.timestamp, state, w.judged.toProto())
	if err != nil {
		return nil, eris.Wrap(err, "failed to encode snapshot")
	}

	return data, nil
}

// Restore replaces the world's ECS state, tick height and command-ID memory from snapshot bytes produced by Snapshot
// or snapshot storage. All component types in the snapshot must already be registered on w.
// Like Tick, it must run on the goroutine that ticks the world (or while no tick is running):
// world state is not safe for concurrent use.
func (w *World) Restore(data []byte) error {
	snap, err := snapshot.Decode(data)
	if err != nil {
		return eris.Wrap(err, "refusing to restore snapshot")
	}

	if err := w.state.fromProto(snap.GetWorldState()); err != nil {
		return eris.Wrap(err, "failed to restore world from snapshot")
	}

	w.judged = commandMemoryFromProto(snap.GetCommandMemory())
	w.dropInitOutputs(snap.GetTickHeight())

	w.currentTick.height = snap.GetTickHeight() + 1

	return nil
}

// dropInitOutputs drops the events and system events Init queued, when restoring a snapshot labeled
// label replaces the state Init built before any tick ran. Those outputs went out in the world's
// first life, which the snapshot continues; sending them again would replay Init mid-game. A
// snapshot from before tick 0, as a debug reset leaves, continues a world that never sent them, so
// they stay.
func (w *World) dropInitOutputs(label uint64) {
	if w.currentTick.height != 0 || label == labelBeforeTickZero {
		return
	}

	w.events.clear()
	w.systemEvents.clear()
}

// encodeSnapshot encodes component payloads, then marshals the complete protobuf container once.
// Encoding completes on the tick before owned bytes are handed to the writer. Unencodable state
// fails fast, before any partial snapshot can be published or stored.
//
// tick is the label stamped into the envelope's tick_height, supplied by the caller so the same
// world state can be labeled with the pre-increment height (persistState, the final shutdown
// snapshot) rather than always reading w.currentTick.height.
func (w *World) encodeSnapshot(tick uint64, timestamp time.Time) []byte {
	state, err := w.state.toProto()
	if err != nil {
		panic(err)
	}

	data, err := snapshot.Encode(tick, timestamp, state, w.judged.toProto())
	if err != nil {
		panic(err)
	}

	return data
}

func (w *World) restore(ctx context.Context) (err error) {
	ctx, span := trace.New(ctx, spanRestore)
	defer func() { span.EndWithErr(err) }()

	logger := w.tel.GetLogger("snapshot")

	logger.Debug().Msg("restoring from snapshot")

	data, err := w.snapshotStorage.Load(ctx)
	if err != nil {
		if eris.Is(err, snapshot.ErrSnapshotNotFound) {
			logger.Debug().Msg("no snapshot found")
			return nil
		}

		return eris.Wrap(err, "failed to load snapshot")
	}

	// Decode validates the bytes and refuses versions this build cannot read.
	snap, err := snapshot.Decode(data)
	if err != nil {
		return eris.Wrap(err, "refusing to restore snapshot")
	}

	if err := w.state.fromProto(snap.GetWorldState()); err != nil {
		return eris.Wrap(err, "failed to restore world from snapshot")
	}

	w.judged = commandMemoryFromProto(snap.GetCommandMemory())
	w.dropInitOutputs(snap.GetTickHeight())

	// Update the tick only after a successful restore. labelBeforeTickZero wraps to height 0.
	w.currentTick.height = snap.GetTickHeight() + 1

	// Publish the restored state for GetState; a no-op when the debug service is disabled. Reset
	// state is published under label 0, as reset does.
	if w.debug != nil && snap.GetTickHeight() == labelBeforeTickZero {
		data = w.encodeSnapshot(0, w.currentTick.timestamp)
	}

	w.debug.publishState(data)

	return nil
}

// useSyncSnapshotStorage swaps the world's snapshot storage and installs a synchronous writer backed
// by it, so a test observes every Write immediately. It stops any writer the world already holds.
func (w *World) useSyncSnapshotStorage(store snapshot.Storage) {
	if w.snapshotWriter != nil {
		w.snapshotWriter.Stop(context.Background())
	}

	w.snapshotStorage = store
	w.snapshotWriter = snapshot.NewSyncWriter(store, w.tel.GetLogger("snapshot"))
}

// toProto captures an entity-major snapshot with independently encoded MessagePack payloads.
// Entities are serialized in ascending index order and their components in ascending componentID
// order, preserving full wire compatibility with snapshots and the World CLI debugger.
func (ws *ecsState) toProto() (*cardinalv1.WorldState, error) {
	if ws.checkAliases {
		if err := ws.checkNoAliases(); err != nil {
			panic(err)
		}
	}

	state := &cardinalv1.WorldState{
		NextId:      uint32(len(ws.entities)), //nolint:gosec // bounded by maxEntityIndex
		Components:  append([]string(nil), ws.components.names...),
		Generations: make([]uint32, len(ws.entities)),
	}

	for index, rec := range ws.entities {
		state.Generations[index] = rec.generation
		if !rec.alive {
			continue
		}

		entity, err := ws.encodeEntity(uint32(index), rec)
		if err != nil {
			return nil, err
		}

		state.Entities = append(state.Entities, entity)
	}

	return state, nil
}

func (ws *ecsState) encodeEntity(idx uint32, rec entityRecord) (*cardinalv1.Entity, error) {
	eid := newEntityID(idx, rec.generation)
	entity := &cardinalv1.Entity{Id: uint64(eid)}

	for m := rec.mask; m != 0; {
		cid := uint32(bits.TrailingZeros64(m)) //nolint:gosec // 0..63
		m &= m - 1

		payload, err := ws.stores[cid].encodeIndex(idx)
		if err != nil {
			return nil, eris.Wrapf(err, "failed to snapshot entity %v", eid)
		}

		entity.Components = append(entity.Components, cid)
		entity.Payloads = append(entity.Payloads, payload)
	}

	if err := ws.encodeExtraComponents(entity, idx, eid); err != nil {
		return nil, err
	}

	return entity, nil
}

func (ws *ecsState) encodeExtraComponents(entity *cardinalv1.Entity, idx uint32, eid EntityID) error {
	if ws.extraMasks == nil {
		return nil
	}

	bm, exists := ws.extraMasks[idx]
	if !exists {
		return nil
	}

	var encodeErr error

	bm.Range(func(cid uint32) {
		if encodeErr != nil {
			return
		}

		payload, err := ws.stores[cid].encodeIndex(idx)
		if err != nil {
			encodeErr = eris.Wrapf(err, "failed to snapshot entity %v", eid)
			return
		}

		entity.Components = append(entity.Components, cid)
		entity.Payloads = append(entity.Payloads, payload)
	})

	return encodeErr
}

// fromProto rebuilds world state from a decoded snapshot into fresh temporary stores first, then
// swaps every store's data atomically at commit so a bad snapshot never mutates live state and
// existing caller Store handles remain valid.
func (ws *ecsState) fromProto(pb *cardinalv1.WorldState) error {
	if pb == nil {
		return eris.New("snapshot has no world state")
	}

	table := pb.GetComponents()

	tableCIDs, err := ws.mapSnapshotComponents(table)
	if err != nil {
		return err
	}

	nextIndex := pb.GetNextId()

	freeCount := int64(nextIndex) - int64(len(pb.GetEntities()))
	if freeCount < 0 {
		return eris.Errorf("snapshot has %d entities but next_id is only %d", len(pb.GetEntities()), nextIndex)
	}

	// One generation per index bounds every allocation below by the decoded snapshot's size, so a
	// small snapshot with a huge next_id cannot allocate billions of free indices. No separate
	// free-ID limit applies: the live world reaches any free count by mass destroys.
	generations := pb.GetGenerations()
	if int64(len(generations)) != int64(nextIndex) {
		return eris.Errorf("snapshot has %d generations but next_id is %d", len(generations), nextIndex)
	}

	next, err := ws.newRestoreWorldState(generations)
	if err != nil {
		return err
	}

	prev := int64(-1)

	for _, ent := range pb.GetEntities() {
		eid := EntityID(ent.GetId())

		index := int64(eid.index())
		if index <= prev {
			return eris.Errorf("snapshot entities not strictly ascending at index %d", index)
		}

		if index >= int64(nextIndex) {
			return eris.Errorf("snapshot entity index %d is not below next_id %d", index, nextIndex)
		}

		prev = index

		if err := next.restoreEntity(eid, ent, table, tableCIDs); err != nil {
			return err
		}
	}

	next.free, next.retired = freeIndices(next.entities, freeCount)

	// Commit: swap each store's data in place so caller handles keep pointing at live data.
	ws.resetEpoch++
	ws.structVersion++
	ws.epoch = 1
	ws.entities = next.entities
	ws.extraMasks = next.extraMasks
	ws.free = next.free
	ws.retired = next.retired

	for cid := range ws.stores {
		ws.stores[cid].swapData(next.stores[cid])
	}

	return nil
}

func (ws *ecsState) mapSnapshotComponents(table []string) ([]componentID, error) {
	tableCIDs := make([]componentID, len(table))

	var seen bitmap.Bitmap

	for i, name := range table {
		cid, err := ws.components.getID(name)
		if err != nil {
			tableCIDs[i] = invalidComponentID
			continue
		}

		if seen.Contains(cid) {
			return nil, eris.Errorf("snapshot name table repeats component %q", name)
		}

		seen.Set(cid)
		tableCIDs[i] = cid
	}

	return tableCIDs, nil
}

func (ws *ecsState) newRestoreWorldState(generations []uint32) (*ecsState, error) {
	next := &ecsState{
		components: ws.components,
		stores:     make([]abstractStore, len(ws.stores)),
		entities:   make([]entityRecord, len(generations)),
		epoch:      1,
	}
	for cid, store := range ws.stores {
		next.stores[cid] = store.newEmpty(next)
	}

	for index, generation := range generations {
		if generation == 0 {
			return nil, eris.Errorf("snapshot index %d has generation 0, which is never valid", index)
		}

		next.entities[index] = entityRecord{generation: generation, alive: false}
	}

	return next, nil
}

// freeIndices returns the reusable dead indices in ascending order, which is a valid min-heap, and
// the number of retired ones.
func freeIndices(entities []entityRecord, capacity int64) ([]uint32, int) {
	free := make([]uint32, 0, capacity)
	retired := 0

	for index, rec := range entities {
		switch {
		case rec.alive:
		case rec.generation == retiredGeneration:
			retired++
		default:
			free = append(free, uint32(index))
		}
	}

	return free, retired
}

func (ws *ecsState) restoreEntity(
	eid EntityID, ent *cardinalv1.Entity, table []string, tableCIDs []componentID,
) error {
	idx := eid.index()
	rec := &ws.entities[idx]

	if eid.generation() != rec.generation {
		return eris.Errorf("snapshot entity %v has generation %d, but index %d has generation %d",
			eid, eid.generation(), idx, rec.generation)
	}

	idxs := ent.GetComponents()
	payloads := ent.GetPayloads()

	if len(idxs) != len(payloads) {
		return eris.Errorf("snapshot entity %v has %d component indices but %d payloads",
			eid, len(idxs), len(payloads))
	}

	rec.alive = true
	rec.born = 0

	last := int64(-1)
	for k, idxInTable := range idxs {
		if int64(idxInTable) <= last {
			return eris.Errorf("snapshot entity %v component indices not strictly ascending", eid)
		}

		if int(idxInTable) >= len(tableCIDs) {
			return eris.Errorf("snapshot entity %v component index %d outside the name table", eid, idxInTable)
		}

		cid := tableCIDs[idxInTable]
		if cid == invalidComponentID {
			return eris.Errorf("snapshot entity %v holds component %q, which this build does not register",
				eid, table[idxInTable])
		}

		last = int64(idxInTable)

		if err := ws.stores[cid].decodeIndex(idx, payloads[k]); err != nil {
			return eris.Wrapf(err, "failed to restore entity %v", eid)
		}
	}

	return nil
}

func (ws *ecsState) encodeState() []byte {
	state, err := ws.toProto()
	if err != nil {
		panic(err)
	}

	data, err := proto.MarshalOptions{}.MarshalAppend(nil, state)
	if err != nil {
		panic(err)
	}

	return data
}
