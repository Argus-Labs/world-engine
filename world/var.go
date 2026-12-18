package world

import (
	"bytes"
	"unsafe"
)

// Var is a store of one value, a singleton. Create one with [NewVar] inside a [Factory]. Its
// value starts as the zero value, and a reset of the run sets it back unless it is [PerWorld].
//
// Get works at any time; Set, Update and Mut only inside a tick, a [World.Do] or a restore hook.
// A Public var reports a write in the [ChangeSet]; one whose type holds a slice or a map is
// compared by its encoding at every commit instead, as a replicated [Table] is.
type Var[T any] struct {
	v *varStore[T]
}

// NewVar registers a var of T under the wire name name. It takes Private (the default) or Public,
// and PerWorld.
func NewVar[T any](reg *Registry, name string, opts ...Option) Var[T] {
	entry := register[T](reg, name, KindVar, opts)
	w := reg.w
	v := &varStore[T]{w: w, entry: entry, replicated: entry.Visibility != Private}
	v.compare = v.replicated && entry.HasRefFields

	if w.byName[name] == entry {
		w.vars = append(w.vars, v)
	}

	return Var[T]{v: v}
}

// Get returns a copy of the value. A type that holds a slice or a map shares that storage with
// the var.
func (vr Var[T]) Get() T {
	return vr.v.value
}

// Set replaces the value.
func (vr Var[T]) Set(x T) {
	vr.v.w.checkWritable("Var.Set")
	vr.v.value = x
	vr.v.dirty = true
}

// Update calls fn with a pointer to the value. The pointer must not be kept past fn.
func (vr Var[T]) Update(fn func(value *T)) {
	fn(vr.Mut())
}

// Mut returns a pointer to the value for writing. Writes through it are seen by the commit of the
// tick, Do or restore hook it was taken in.
func (vr Var[T]) Mut() *T {
	vr.v.w.checkWritable("Var.Mut")
	vr.v.dirty = true

	return &vr.v.value
}

// varStore holds one var's value.
type varStore[T any] struct {
	w     *World
	entry *SchemaEntry
	value T
	// replicated is set for a Public var, compare for one compared by encoding.
	replicated, compare bool
	dirty               bool
	// last is the value's encoding as of the last commit, for compare.
	last    []byte
	scratch []byte
}

func (v *varStore[T]) entryOf() *SchemaEntry { return v.entry }
func (v *varStore[T]) ptr() unsafe.Pointer   { return unsafe.Pointer(&v.value) }

func (v *varStore[T]) zero() {
	var zero T

	v.value = zero
}

func (v *varStore[T]) settleLoad() {
	v.dirty = false
	v.last = v.last[:0]
}

func (v *varStore[T]) loadCopy(src unsafe.Pointer) error {
	return deepCopy(v.entry, unsafe.Pointer(&v.value), src)
}

// commit ends the tick for this var and reports whether a replicated var changed.
func (v *varStore[T]) commit() bool {
	changed := v.dirty && v.replicated
	v.dirty = false

	if v.compare {
		v.scratch = encode(v.entry, v.scratch[:0], &v.value)
		changed = !bytes.Equal(v.scratch, v.last)
		v.last = append(v.last[:0], v.scratch...)
	}

	return changed
}

// commitReset sets a var of the run back to the zero value and reports whether it is replicated.
func (v *varStore[T]) commitReset() bool {
	v.zero()
	v.dirty = true

	return v.commit()
}

// anyVar is a var whose type the caller does not know.
type anyVar interface {
	entryOf() *SchemaEntry
	ptr() unsafe.Pointer
	commit() bool
	commitReset() bool
	zero()
	loadCopy(src unsafe.Pointer) error
	settleLoad()
}
