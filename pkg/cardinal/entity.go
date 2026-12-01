package cardinal

import (
	"fmt"
	"math"
	"math/bits"
	"sync"

	"github.com/argus-labs/world-engine/pkg/assert"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/kelindar/bitmap"
	"github.com/rotisserie/eris"
	"google.golang.org/protobuf/proto"
)

// EntityID identifies an entity in this world. It pairs the entity's index with a generation that
// advances when the entity is destroyed, so an ID kept past that point, in a component field, a map
// key, a command or a client, stops resolving instead of referring to a later entity that reuses the
// index: lookups report the entity as not found, exactly as for a destroyed one. The zero ID never
// refers to an entity. Store the full 64-bit value; converting it to a narrower integer drops the
// generation. A stored ID is not removed with its entity, so delete map keys and other references in
// the system that destroys the entity.
type EntityID uint64

func newEntityID(index, generation uint32) EntityID {
	return EntityID(generation)<<32 | EntityID(index)
}

func (e EntityID) index() uint32 { return uint32(e) } //nolint:gosec // the low 32 bits are the index

func (e EntityID) generation() uint32 { return uint32(e >> 32) }

// String formats the ID as its index and generation, such as 7v1 for index 7 at generation 1.
func (e EntityID) String() string { return fmt.Sprintf("%dv%d", e.index(), e.generation()) }

const (
	maxEntityIndex     = math.MaxUint32 - 1
	firstGeneration    = 1
	initialEntityCap   = 128
	maxRestoreFreeIDs  = 1 << 24 // 16.7M IDs
	invalidComponentID = componentID(maxComponentID + 1)
)

// entityRecord is the entity table entry for one entity index.
type entityRecord struct {
	mask       uint64 // Bits 0..63: presence of registered component IDs 0..63
	born       uint64 // Creation epoch, used to skip newly created/reused indices mid-iteration
	generation uint32 // Generation of the current (or next) entity at this index; never 0
	alive      bool   // Whether this index currently holds a live entity
}

// ecsState owns the entity table, free-index min-heap, and component stores. It is not safe for
// concurrent use: only the tick goroutine touches it. Off-tick readers (debug GetState) use the
// published snapshot bytes, and off-tick control (debug Reset) is handed to the tick loop.
type ecsState struct {
	components componentManager         // Component type registry
	stores     []abstractStore          // One store per registered componentID
	entities   []entityRecord           // Entity table indexed by entity index
	extraMasks map[uint32]bitmap.Bitmap // Lazily populated only for entities holding component IDs >= 64
	free       []uint32                 // Min-heap of reusable entity indices (smallest first)

	epoch         uint64    // Monotonic creation sequence (starts at 1; restored entities have born=0)
	structVersion uint64    // Incremented on Create, Destroy, Set(attach), Remove, Reset, Restore
	resetEpoch    uint64    // Incremented on Reset and Restore to abort in-flight iterators
	inTick        bool      // True while a tick/system is executing; defers freed slot reuse until endTick
	sweepEvery    int       // Ticks between idle-slab sweeps; tests lower it
	sinceSweep    int       // Ticks since the last idle-slab sweep
	checkAliases  bool      // When true, toProto verifies no two components share slices/maps/pointers
	wordPool      sync.Pool // Pooled bitWord slices for queries exceeding stackWordBufSize
}

func newECSState() *ecsState {
	return &ecsState{
		components: newComponentManager(),
		stores:     make([]abstractStore, 0),
		entities:   make([]entityRecord, 0, initialEntityCap),
		free:       make([]uint32, 0),
		epoch:      1,
		sweepEvery: slabSweepInterval,
		wordPool:   newWordPool(),
	}
}

func (ws *ecsState) getWordBuf() *wordSnapshotBuf {
	buf, ok := ws.wordPool.Get().(*wordSnapshotBuf)
	if !ok {
		return &wordSnapshotBuf{words: make([]bitWord, 0, 64)}
	}

	buf.words = buf.words[:0]

	return buf
}

func (ws *ecsState) putWordBuf(buf *wordSnapshotBuf) {
	buf.words = buf.words[:0]
	ws.wordPool.Put(buf)
}

// reset clears all entities and component data while preserving registered component stores so
// existing caller Store handles stay valid across Reset.
func (ws *ecsState) reset() {
	ws.resetEpoch++
	ws.structVersion++
	ws.epoch = 1

	for _, store := range ws.stores {
		store.resetData()
	}

	clear(ws.entities)
	ws.entities = ws.entities[:0]
	ws.extraMasks = nil
	ws.free = ws.free[:0]
}

// -------------------------------------------------------------------------------------------------
// Entity lifecycle
// -------------------------------------------------------------------------------------------------

func (ws *ecsState) alive(eid EntityID) bool {
	idx := eid.index()
	if uint64(idx) >= uint64(len(ws.entities)) {
		return false
	}

	rec := ws.entities[idx]

	return rec.alive && rec.generation == eid.generation()
}

func (ws *ecsState) setEntityComponentBit(idx uint32, cid componentID) {
	if cid < 64 {
		ws.entities[idx].mask |= uint64(1) << cid
		return
	}

	if ws.extraMasks == nil {
		ws.extraMasks = make(map[uint32]bitmap.Bitmap)
	}

	bm := ws.extraMasks[idx]
	bm.Set(cid)
	ws.extraMasks[idx] = bm
}

func (ws *ecsState) clearEntityComponentBit(idx uint32, cid componentID) {
	if cid < 64 {
		ws.entities[idx].mask &^= uint64(1) << cid
		return
	}

	if ws.extraMasks == nil {
		return
	}

	bm, exists := ws.extraMasks[idx]
	if !exists {
		return
	}

	bm.Remove(cid)

	if bm.Count() == 0 {
		delete(ws.extraMasks, idx)
	} else {
		ws.extraMasks[idx] = bm
	}
}

func (ws *ecsState) entityHasExactMask(idx uint32, wantMask uint64, wantExtra bitmap.Bitmap, wantHasExtra bool) bool {
	if ws.entities[idx].mask != wantMask {
		return false
	}

	if !wantHasExtra {
		if ws.extraMasks == nil {
			return true
		}

		_, hasExtra := ws.extraMasks[idx]

		return !hasExtra
	}

	if ws.extraMasks == nil {
		return false
	}

	bm, exists := ws.extraMasks[idx]
	if !exists || bm.Count() != wantExtra.Count() {
		return false
	}

	for i, required := range wantExtra {
		if required == 0 {
			continue
		}

		if i >= len(bm) || bm[i]&required != required {
			return false
		}
	}

	return true
}

func (ws *ecsState) newEntity() EntityID {
	ws.epoch++

	var index uint32
	if len(ws.free) > 0 {
		index = ws.popFree()
		rec := &ws.entities[index]
		rec.alive = true
		rec.mask = 0
		rec.born = ws.epoch
	} else {
		assert.That(len(ws.entities) <= maxEntityIndex, "max number of entities exceeded")
		index = uint32(len(ws.entities)) //nolint:gosec // bounded by maxEntityIndex

		if len(ws.entities) == cap(ws.entities) {
			grown := make([]entityRecord, len(ws.entities), max(2*cap(ws.entities), 1))
			copy(grown, ws.entities)
			ws.entities = grown
		}

		ws.entities = append(ws.entities, entityRecord{
			generation: firstGeneration,
			alive:      true,
			born:       ws.epoch,
		})
	}

	ws.structVersion++

	return newEntityID(index, ws.entities[index].generation)
}

func (ws *ecsState) removeEntity(eid EntityID) bool {
	if !ws.alive(eid) {
		return false
	}

	idx := eid.index()
	rec := &ws.entities[idx]

	for m := rec.mask; m != 0; {
		cid := bits.TrailingZeros64(m)
		m &= m - 1

		ws.stores[cid].removeUnchecked(idx)
	}

	rec.mask = 0

	if ws.extraMasks != nil {
		if bm, exists := ws.extraMasks[idx]; exists {
			bm.Range(func(cid uint32) {
				ws.stores[cid].removeUnchecked(idx)
			})
			delete(ws.extraMasks, idx)
		}
	}

	rec.alive = false
	rec.generation++

	if rec.generation == 0 {
		rec.generation = firstGeneration
	}

	ws.pushFree(idx)
	ws.structVersion++

	return true
}

// free is a min-heap so newEntity always reuses the smallest freed index, matching snapshot restore.
func (ws *ecsState) pushFree(index uint32) {
	ws.free = append(ws.free, index)
	for i := len(ws.free) - 1; i > 0; {
		parent := (i - 1) / 2
		if ws.free[parent] <= ws.free[i] {
			break
		}

		ws.free[parent], ws.free[i] = ws.free[i], ws.free[parent]
		i = parent
	}
}

func (ws *ecsState) popFree() uint32 {
	smallest := ws.free[0]
	last := len(ws.free) - 1
	ws.free[0] = ws.free[last]
	ws.free = ws.free[:last]

	for i := 0; ; {
		left, right, lowest := 2*i+1, 2*i+2, i
		if left < len(ws.free) && ws.free[left] < ws.free[lowest] {
			lowest = left
		}

		if right < len(ws.free) && ws.free[right] < ws.free[lowest] {
			lowest = right
		}

		if lowest == i {
			return smallest
		}

		ws.free[i], ws.free[lowest] = ws.free[lowest], ws.free[i]
		i = lowest
	}
}

// -------------------------------------------------------------------------------------------------
// Serialization
// -------------------------------------------------------------------------------------------------

func (ws *ecsState) beginTick() {
	ws.inTick = true
}

// slabSweepInterval is how many ticks pass between idle-slab sweeps. A sweep releases slabs whose
// slots have all been free since the previous sweep, so a store that refills within one interval,
// such as waves spawned and destroyed every tick, keeps its slabs and does not allocate. A slab is
// released 1,024 to 2,048 ticks after it empties: 17 to 34 seconds at 60 ticks per second.
const slabSweepInterval = 1024

func (ws *ecsState) endTick() {
	ws.inTick = false

	for _, store := range ws.stores {
		store.flushTickQuarantine()
	}

	ws.sinceSweep++
	if ws.sinceSweep >= ws.sweepEvery {
		ws.sinceSweep = 0
		ws.releaseIdleSlabs()
	}
}

// releaseIdleSlabs runs one idle-slab sweep over every store.
func (ws *ecsState) releaseIdleSlabs() {
	for _, store := range ws.stores {
		store.releaseIdleSlabs()
	}
}

func (ws *ecsState) checkNoAliases() error {
	tr := newAliasTracker()

	for _, store := range ws.stores {
		if err := store.checkAliasesInto(tr); err != nil {
			return err
		}
	}

	return nil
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

	if freeCount > maxRestoreFreeIDs {
		return eris.Errorf("snapshot implies %d free entity ids, above the %d restore limit",
			freeCount, maxRestoreFreeIDs)
	}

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

	next.free = freeIndices(next.entities, freeCount)

	// Commit: swap each store's data in place so caller handles keep pointing at live data.
	ws.resetEpoch++
	ws.structVersion++
	ws.epoch = 1
	ws.entities = next.entities
	ws.extraMasks = next.extraMasks
	ws.free = next.free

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

func freeIndices(entities []entityRecord, capacity int64) []uint32 {
	free := make([]uint32, 0, capacity)

	for index, rec := range entities {
		if !rec.alive {
			free = append(free, uint32(index))
		}
	}

	return free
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

var (
	errEntityNotFound      = eris.New("entity does not exist")
	errComponentNotFound   = eris.New("component is not registered")
	errComponentNotPresent = eris.New("entity does not have component")
	errSystemEventNotFound = eris.New("system event is not registered")
)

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

// checkWorld checks structural ECS invariants that must always hold regardless of game logic.
func (ws *ecsState) checkWorld() error {
	if len(ws.stores) != int(ws.components.nextID) {
		return eris.Errorf("stores len %d != components nextID %d", len(ws.stores), ws.components.nextID)
	}

	expectedPerStore := make([]map[uint32]struct{}, len(ws.stores))
	for cid := range ws.stores {
		expectedPerStore[cid] = make(map[uint32]struct{})
	}

	liveCount, err := ws.checkEntitiesInvariants(expectedPerStore)
	if err != nil {
		return err
	}

	if err := ws.checkFreeHeapInvariants(liveCount); err != nil {
		return err
	}

	// Check every store's slabs, freelist, quarantine, sparse pages, and 2-level presence bitset.
	for cid, store := range ws.stores {
		if err := store.checkInvariants(expectedPerStore[cid]); err != nil {
			return err
		}
	}

	return nil
}

func (ws *ecsState) checkEntitiesInvariants(expectedPerStore []map[uint32]struct{}) (int, error) {
	liveCount := 0

	for index, rec := range ws.entities {
		if rec.generation == 0 {
			return 0, eris.Errorf("index %d has generation 0", index)
		}

		idx := uint32(index)

		if !rec.alive {
			if err := ws.checkDeadEntityInvariants(index, idx, rec); err != nil {
				return 0, err
			}

			continue
		}

		liveCount++

		if err := ws.collectEntityMask(index, idx, rec.mask, expectedPerStore); err != nil {
			return 0, err
		}

		if err := ws.checkExtraMaskInvariants(idx, expectedPerStore); err != nil {
			return 0, err
		}
	}

	return liveCount, nil
}

func (ws *ecsState) checkDeadEntityInvariants(index int, idx uint32, rec entityRecord) error {
	if rec.mask != 0 {
		return eris.Errorf("dead index %d has non-zero mask %x", index, rec.mask)
	}

	if ws.extraMasks != nil {
		if _, exists := ws.extraMasks[idx]; exists {
			return eris.Errorf("dead index %d still in extraMasks", index)
		}
	}

	return nil
}

func (ws *ecsState) collectEntityMask(
	index int, idx uint32, mask uint64, expectedPerStore []map[uint32]struct{},
) error {
	for m := mask; m != 0; {
		cid := bits.TrailingZeros64(m)
		m &= m - 1

		if cid >= len(ws.stores) {
			return eris.Errorf("entity %d mask bit %d out of range", index, cid)
		}

		expectedPerStore[cid][idx] = struct{}{}
	}

	return nil
}

func (ws *ecsState) checkExtraMaskInvariants(idx uint32, expectedPerStore []map[uint32]struct{}) error {
	if ws.extraMasks == nil {
		return nil
	}

	bm, exists := ws.extraMasks[idx]
	if !exists {
		return nil
	}

	if bm.Count() == 0 {
		return eris.Errorf("entity %d has empty extraMasks entry", idx)
	}

	var rangeErr error

	bm.Range(func(cid uint32) {
		if rangeErr != nil {
			return
		}

		if cid < 64 {
			rangeErr = eris.Errorf("extraMasks holds cid %d < 64", cid)
			return
		}

		if int(cid) >= len(ws.stores) {
			rangeErr = eris.Errorf("entity %d extraMask cid %d out of range", idx, cid)
			return
		}

		expectedPerStore[cid][idx] = struct{}{}
	})

	return rangeErr
}

func (ws *ecsState) checkFreeHeapInvariants(liveCount int) error {
	freeSeen := make(map[uint32]struct{}, len(ws.free))
	for i, index := range ws.free {
		if _, dup := freeSeen[index]; dup {
			return eris.Errorf("duplicate free index %d", index)
		}

		freeSeen[index] = struct{}{}

		if int(index) >= len(ws.entities) {
			return eris.Errorf("free index %d beyond entity table", index)
		}

		if ws.entities[index].alive {
			return eris.Errorf("index %d is both free and alive", index)
		}

		if i > 0 {
			parent := (i - 1) / 2
			if ws.free[parent] > index {
				return eris.Errorf("free min-heap violated at %d", i)
			}
		}
	}

	if len(ws.entities) != liveCount+len(ws.free) {
		return eris.Errorf("entity table has %d entries but live=%d + free=%d",
			len(ws.entities), liveCount, len(ws.free))
	}

	return nil
}
