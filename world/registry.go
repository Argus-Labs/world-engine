package world

import (
	"errors"
	"reflect"
)

// Registry is what a [Factory] registers the game's stores, messages and lifecycle hooks with. It
// is valid only while the factory runs: [New] closes it before it returns, and registering on a
// closed registry panics.
//
// A registration that is invalid (a bad wire name, a duplicate, a type that cannot travel on the
// wire, an option that does not apply) still returns a usable handle, so the factory can finish;
// New then fails with every such error joined.
type Registry struct {
	w      *World
	closed bool
	errs   []error
}

// OnRestore registers a hook that runs after [World.Load] has loaded a state, in registration
// order and before the game's own [Restorer.OnRestore]. Libraries rebuild what they keep outside
// the world's stores here. A hook may spawn, destroy and write stores; it cannot emit events.
func (r *Registry) OnRestore(fn func(ctx *RestoreContext)) {
	r.open("OnRestore")

	if fn != nil {
		r.w.onRestore = append(r.w.onRestore, fn)
	}
}

// OnReset registers a hook that runs when a tick that called [Context.Reset] commits, after the
// run's stores are wiped and before the next tick runs Init. A hook drops what it keeps outside
// the world's stores; it must not write to them.
func (r *Registry) OnReset(fn func()) {
	r.open("OnReset")

	if fn != nil {
		r.w.onReset = append(r.w.onReset, fn)
	}
}

// OnDestroy registers a hook called for every entity [Entities.Destroy] destroys, descendants
// included, right after they are hidden. It is not called for the entities a reset of the run
// wipes: [Registry.OnReset] covers those.
func (r *Registry) OnDestroy(fn func(e Entity)) {
	r.open("OnDestroy")

	if fn != nil {
		r.w.onDestroy = append(r.w.onDestroy, fn)
	}
}

func (r *Registry) open(what string) {
	if r.closed {
		panic("world: Registry." + what + " called after the game was built")
	}
}

func (r *Registry) fail(err error) {
	r.errs = append(r.errs, err)
}

func (r *Registry) err() error {
	return errors.Join(r.errs...)
}

// register validates a registration of T under name and adds its schema entry. The entry is
// returned even when the registration is invalid, so the caller can build a working handle; the
// error is kept for New.
func register[T any](r *Registry, name string, kind Kind, opts []Option) *SchemaEntry {
	r.open("New" + string(kind))

	goType := reflect.TypeFor[T]()
	entry := &SchemaEntry{Name: name, Kind: kind, Type: goType, fallback: reflectCodec{typ: goType}}
	w := r.w

	refs, err := checkType(goType)
	entry.HasRefFields = refs

	switch {
	case err != nil:
		r.fail(errorf(err, "%s %s", kind, name))
	case !validName(name):
		r.fail(errorf(ErrInvalidName, "%s %q: want dotted identifiers such as \"player.State\"", kind, name))
	case w.byName[name] != nil || w.customNames[name]:
		r.fail(errorf(ErrDuplicateName, "%s %s", kind, name))
	case w.byType[goType] != nil:
		r.fail(errorf(ErrDuplicateType, "%s %s: %s is already registered as %s", kind, name, goType,
			w.byType[goType].Name))
	default:
		if err := applyOptions(entry, opts); err != nil {
			r.fail(err)
		}

		w.byName[name] = entry
		w.byType[goType] = entry
		w.schema = append(w.schema, entry)

		return entry
	}

	// Still fold the options in, so the detached entry behaves as asked.
	_ = applyOptions(entry, opts)

	return entry
}
