package cardinal

import (
	"iter"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// Slice is world-engine's persistent sequence with copy-on-write semantics, re-exported for games
// that want structural sharing or snapshot-cheap clones. Plain Go slices ([]T) are also supported
// directly in components.
type Slice[T any] = immutable.Slice[T]

// SliceOf returns a Slice holding a copy of items. See immutable.SliceOf.
func SliceOf[T any](items ...T) Slice[T] { return immutable.SliceOf(items...) }

// Map is world-engine's persistent sorted map, re-exported for games that want deterministic
// ordered iteration or cheap structural copies. Plain Go maps (map[K]V with string or integer keys)
// are also supported directly in components.
type Map[K immutable.Key, V any] = immutable.Map[K, V]

// MapFrom returns a Map holding every pair in seq, the last value winning for a repeated key. See
// immutable.MapFrom.
func MapFrom[K immutable.Key, V any](seq iter.Seq2[K, V]) Map[K, V] { return immutable.MapFrom(seq) }
