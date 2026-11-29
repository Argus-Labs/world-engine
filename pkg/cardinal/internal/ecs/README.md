# Go ECS (Entity Component System)

A high-performance Entity Component System (ECS) implementation in Go, designed for deterministic
game simulation and direct in-place component mutation.

## Architecture Overview

This ECS stores each component type in its own stable-slot paged `Store[T]`, paired with a 2-level
presence bitset for deterministic ascending-index iteration and fast multi-component queries:

```text
World
├── ComponentManager
│   ├── Component Registry (map[string]ComponentID)
│   └── Store Factories ([]storeFactory)
│
├── Entity Table ([]entityRecord, one per index: alive, generation, born, inline 64-bit mask)
│   ├── Extra Masks (map[uint32]bitmap.Bitmap, lazy for component IDs >= 64)
│   └── Free Indices ([]uint32, min-heap)
│
└── Component Stores ([]abstractStore, indexed by ComponentID)
    └── Store[T]
        ├── Slabs ([]*[64]T, stable addresses, freelist-recycled slots)
        ├── Sparse Pages ([]*[1024]uint32, entity index -> slot)
        └── 2-Level Presence Bitset
            ├── bits ([]uint64, 64 entities per word)
            └── summary ([]uint64, 1 bit per non-zero bits word = 4,096 entities)
```

### Core Components

1. **World (`World`)**:
   - Root container managing ECS state, system schedules, and system events.
   - Registers component types via `RegisterComponent[T]() (*Store[T], error)` and looks them up
     via `Store[T]() (*Store[T], error)`.
   - Handles entity creation, destruction, liveness checks, reset, and protobuf snapshot round-trips.

2. **Entities (entity table)**:
   - `EntityID` is a `uint64`: the index in the low 32 bits and the generation in the high 32 bits.
   - Each index stores its current `generation`, `alive` flag, `born` epoch (for iteration safety
     across same-index reuse), and an inline `uint64` mask for component IDs 0–63 (with a lazy
     overflow bitmap for IDs >= 64).
   - Destroying an entity clears only the stores set in its component mask, increments its
     generation, and pushes its index onto a min-heap so freed indices are reused smallest-first.
   - Generations start at 1 (so the zero ID is never valid) and wrap back to 1 on overflow.
   - Snapshots store every index's generation. Restore rebuilds the free heap and atomically swaps
     store data in place so existing `*Store[T]` handles remain valid across reset and restore.

3. **Stable-Slot Component Stores (`Store[T]`)**:
   - Component values live in fixed-size `[64]T` slabs allocated on demand and recycled via a
     per-store freelist. Values never move on add, remove, or growth.
   - `Get(eid)` returns `(*T, bool)` directly into the slab so callers mutate component fields in
     place without calling `Set` again. Pointers stay valid across entity creation, other entities'
     destruction, and adding/removing other components.
   - Removing a component or destroying an entity immediately zeroes the vacated slab slot so GC can
     reclaim strings, slices, maps, or pointers.
   - Paged `[1024]uint32` sparse tables map entity indices to slab slots while allocating only for
     populated entity-index ranges.

4. **2-Level Bitset Queries (`QuerySpec`, `Iter2`–`Iter4`)**:
   - Every `Store[T]` maintains `bits` and `summary` bitsets indexed by entity index.
   - Multi-component queries intersect `summary` words first (skipping 4,096 absent entities per
     instruction), then intersect `bits` words (64 entities per instruction), yielding entities in
     deterministic ascending index order.
   - Iteration snapshots matched bitset words onto a 16-word stack buffer (1,024 entities with zero
     allocations, falling back to a `sync.Pool` for larger worlds) and uses a version check so
     structural mutations during iteration safely re-validate remaining entities without missing or
     double-visiting any entity.

## Usage Example

```go
// Define a component (Name() is optional; defaults to the Go type name)
type Position struct{ X, Y float32 }

// Create a world and register components
world := ecs.NewWorld()
pos, err := world.RegisterComponent[Position]()

// Create an entity and attach a component
entity := world.Create()
p, err := pos.Set(entity, Position{X: 1, Y: 2})

// Mutate directly in place without calling Set
p.X = 3

// Query components
if p, ok := pos.Get(entity); ok {
    p.Y = 4
}

// Iterate all entities with Position
for eid, p := range pos.All() {
    p.X += 1
    _ = eid
}

// Remove component or destroy entity
_ = pos.Remove(entity)
world.Destroy(entity)
```
