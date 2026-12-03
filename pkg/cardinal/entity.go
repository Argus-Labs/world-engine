package cardinal

import (
	"fmt"
	"math"
	"math/bits"
	"sync"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/kelindar/bitmap"
	"github.com/rotisserie/eris"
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
	retiredGeneration  = math.MaxUint32 // A dead index at this generation is never reused
	initialEntityCap   = 128
	maxRestoreFreeIDs  = 1 << 24 // 16.7M IDs
	invalidComponentID = componentID(maxComponentID + 1)
)

// entityRecord is the entity table entry for one entity index.
type entityRecord struct {
	mask       uint64 // Bits 0..63: presence of registered component IDs 0..63
	born       uint64 // Creation epoch, used to skip newly created/reused indices mid-iteration
	generation uint32 // Generation of the current (or next) entity at this index; never 0. See retiredGeneration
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
	retired    int                      // Dead indices at retiredGeneration, kept off the free heap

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
	ws.retired = 0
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

	// Reissuing an index past its last generation would wrap the generation and revive stale IDs,
	// so the index is retired instead. A live entity at retiredGeneration can come from an older
	// snapshot.
	if rec.generation < retiredGeneration-1 {
		rec.generation++

		ws.pushFree(idx)
	} else {
		rec.generation = retiredGeneration
		ws.retired++
	}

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
// Tick hooks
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

var (
	errEntityNotFound      = eris.New("entity does not exist")
	errComponentNotFound   = eris.New("component is not registered")
	errComponentNotPresent = eris.New("entity does not have component")
)
