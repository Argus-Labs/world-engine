package world

import (
	"fmt"
	"reflect"
	"unsafe"
)

// Kind is the kind of a registered type.
type Kind string

// Kinds of registered type.
const (
	KindComponent Kind = "component"
	KindSingleton Kind = "singleton"
	KindSignal    Kind = "signal"
	KindQueue     Kind = "queue"
	KindCommand   Kind = "command"
	KindEvent     Kind = "event"
	KindOutbox    Kind = "outbox"
)

// SchemaEntry describes one registered type and the options it was declared with. Entries are
// fixed at initialization; the pointers a ChangeSet carries stay valid for the world's life.
type SchemaEntry struct {
	// Name is the wire name, "<module>.<TypeName>".
	Name   string
	Module string
	Kind   Kind
	Type   reflect.Type

	// Visibility applies to components and singletons.
	Visibility Visibility
	// SyncEvery is the replication interval in ticks for a component table; 0 or 1 means every tick.
	SyncEvery int
	// PerWorld is set for a singleton or a queue that survives a reset of the run, and for every
	// outbox.
	PerWorld bool
	// External is set for a signal the host may inject.
	External bool
	// From is the sender kinds accepted for a command or an external signal.
	From Senders
	// About, when set, returns the entity an event at ptr is about.
	About func(ptr unsafe.Pointer) Entity
	// To, when set, returns the identity an event at ptr is addressed to.
	To func(ptr unsafe.Pointer) Identity

	// plan compares and hashes values of Type.
	plan *typePlan
}

// Same reports whether the values at a and b, both of type e.Type, are the same value. It goes by
// the rule the world uses to decide whether a row changed and what the digest covers: field by
// field and bit for bit, except that every NaN is one value, and a List or a Map by what it holds
// and not by how it is stored. It lets an encoder or a test compare two values of a registered
// type without knowing the type. It allocates nothing.
func (e *SchemaEntry) Same(a, b unsafe.Pointer) bool {
	if e.plan == nil {
		panic("world: SchemaEntry.Same on an entry no world registered")
	}

	return e.plan.equal(a, b)
}

// Schema returns every registered type, in manifest order, with the options it was declared with.
func (s *World) Schema() []SchemaEntry {
	out := make([]SchemaEntry, len(s.schema))
	for i, entry := range s.schema {
		out[i] = *entry
	}

	return out
}

// declare validates a state or message type and gives it a wire name.
func declare[T any](b *worldBuilder, module moduleRef, kind Kind, opts []Option) (*SchemaEntry, *typePlan, error) {
	goType := reflect.TypeFor[T]()
	if err := validateRegistered(goType, kind); err != nil {
		return nil, nil, err
	}

	entry := &SchemaEntry{Name: module.name + "." + goType.Name(), Module: module.name, Kind: kind, Type: goType}
	if err := applyOptions[T](entry, opts); err != nil {
		return nil, nil, err
	}

	defaultSenders(entry)

	plan, err := b.plans.plan(goType)
	if err != nil {
		return nil, nil, err
	}

	entry.plan = plan

	s := b.world
	if existing, dup := s.byType[goType]; dup {
		return nil, nil, fmt.Errorf("%w: %s already registered as %s", ErrDuplicateType, goType.String(), existing.Name)
	}

	if existing, dup := s.byName[entry.Name]; dup {
		return nil, nil, fmt.Errorf("%w: wire name %s already claimed by %s",
			ErrDuplicateType, entry.Name, existing.Type.String())
	}

	s.byType[goType] = entry
	s.byName[entry.Name] = entry
	s.schema = append(s.schema, entry)

	return entry, plan, nil
}

// lookupByType resolves T in a world's type-indexed registry and asserts it to Target.
func lookupByType[T any, Target any, Raw any](m map[reflect.Type]Raw, kind string) (Target, error) {
	goType := reflect.TypeFor[T]()

	raw, ok := m[goType]
	if !ok {
		var zero Target
		return zero, fmt.Errorf("%w: %s %s", ErrUndeclaredType, kind, goType.String())
	}

	val, ok := any(raw).(Target)
	if !ok {
		var zero Target
		return zero, fmt.Errorf("%w: %s %s type mismatch", ErrInvalidType, kind, goType.String())
	}

	return val, nil
}
