package world

import (
	"fmt"
	"reflect"

	"github.com/argus-labs/world-engine/world/msgpack"
)

// Registry collects store, message, and lifecycle hook registrations inside a [Factory].
type Registry struct {
	w               *World
	regs            []msgpack.Registration
	nestedOverrides map[reflect.Type]string
	err             error
}

// OnRestore registers a hook that runs after snapshot restore and before [Restorer.OnRestore].
func (r *Registry) OnRestore(fn func(ctx *Context)) {
	if fn != nil {
		r.w.onRestore = append(r.w.onRestore, fn)
	}
}

// OnReset registers a hook that runs when a reset commits, before [Resetter.OnReset].
func (r *Registry) OnReset(fn func(ctx *Context)) {
	if fn != nil {
		r.w.onReset = append(r.w.onReset, fn)
	}
}

// OnCommit registers a hook that runs at the end of every tick (used by [Map] and world/bag for
// tombstone compaction).
func (r *Registry) OnCommit(fn func()) {
	if fn != nil {
		r.w.onCommit = append(r.w.onCommit, fn)
	}
}

// WithNestedName overrides the generated C#/TS class name for an unregistered nested struct type T,
// resolving cross-package name collisions.
func WithNestedName[T any](reg *Registry, name string) {
	if reg.nestedOverrides == nil {
		reg.nestedOverrides = make(map[reflect.Type]string)
	}

	reg.nestedOverrides[reflect.TypeFor[T]()] = name
}

func (r *Registry) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

func (r *Registry) registerType(
	name string, kind msgpack.Kind, vt reflect.Type,
) (*msgpack.Coder, uint32) {
	vc, err := msgpack.Compile(vt)
	if err != nil {
		r.fail(fmt.Errorf("world: register %s %q: %w", kind, name, err))
		return nil, 0
	}

	r.regs = append(r.regs, msgpack.Registration{
		Name:      name,
		Kind:      kind,
		ValueType: vt,
	})

	return vc, msgpack.TypeID(name)
}

func (r *Registry) registerSyncMap(
	name string, kt, vt reflect.Type,
) (*msgpack.Coder, *msgpack.Coder, uint32) {
	kc, err := msgpack.Compile(kt)
	if err != nil {
		r.fail(fmt.Errorf("world: register sync_map %q key: %w", name, err))
		return nil, nil, 0
	}

	vc, err := msgpack.Compile(vt)
	if err != nil {
		r.fail(fmt.Errorf("world: register sync_map %q value: %w", name, err))
		return nil, nil, 0
	}

	r.regs = append(r.regs, msgpack.Registration{
		Name:      name,
		Kind:      msgpack.KindSyncMap,
		KeyType:   kt,
		ValueType: vt,
	})

	return kc, vc, msgpack.TypeID(name)
}
