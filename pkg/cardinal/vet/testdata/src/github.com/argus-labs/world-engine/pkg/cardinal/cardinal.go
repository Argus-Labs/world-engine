// Package cardinal is a stand-in for the framework, with just enough of its shape for the
// fixtures. It sits at the framework's import path, which is how the analyzers recognise the
// framework.
package cardinal

// Entity identifies an entity.
type Entity uint64

// Tick is passed to every system.
type Tick struct{ Number uint64 }

// List is a value type of the framework: a system field of this type is configuration.
type List[T any] struct{ items []T }

// Append adds v to the list.
func (l *List[T]) Append(v T) { l.items = append(l.items, v) }

// Read is a read-only table handle.
type Read[T any] struct{ rows map[Entity]T }

// Get returns the row of e.
func (r Read[T]) Get(e Entity) (T, bool) {
	v, ok := r.rows[e]

	return v, ok
}

// Write is a read-write table handle.
type Write[T any] struct{ rows map[Entity]T }

// Set stores the row of e.
func (w Write[T]) Set(e Entity, v T) { w.rows[e] = v }

// WriteSingleton is a read-write singleton handle.
type WriteSingleton[T any] struct{ value *T }

// Set stores the singleton's value.
func (w WriteSingleton[T]) Set(v T) { *w.value = v }

// Send is a signal handle.
type Send[T any] struct{ buf []T }

// Send appends v to the signal.
func (s *Send[T]) Send(v T) { s.buf = append(s.buf, v) }
