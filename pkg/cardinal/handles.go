package cardinal

import (
	"fmt"
	"iter"
	"reflect"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/command"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/ecs"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/event"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
	"go.opentelemetry.io/otel/metric"
)

// Named is optionally implemented by components, commands, events, and system events to supply a
// wire or snapshot name independent of the Go type name. When omitted, the Go type name is used.
type Named = schema.Named

// AnyComponent is implemented by every Component[T] handle and accepted by Query, With, and Without.
type AnyComponent interface {
	store() ecs.AnyStore
}

// Component is a typed, world-bound handle to one registered component store.
// Obtain a handle from World.RegisterComponent or World.Component; keeping it on a system struct or
// closure avoids runtime registry lookups and turns missing registrations into wiring-time errors.
//
// Get, MustGet, Set, and All return *T directly into stable-address storage so callers mutate
// fields in place without calling Set again. Pointers stay valid across entity creation, other
// entities' destruction, and adding or removing other components; they become invalid when this
// entity's T is removed, this entity is destroyed, or the world resets/restores (outside release
// builds, freed slots are quarantined and checked at end of tick for stale-pointer writes).
// EntityIDs are scoped to the world that created them; do not pass an EntityID from another world.
type Component[T any] struct {
	s *ecs.Store[T]
}

// Name returns the component's registered wire/snapshot name.
func (c Component[T]) Name() string {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Name()
}

// Len returns the number of live entities currently holding this component.
func (c Component[T]) Len() int {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Len()
}

// Has reports whether live entity eid currently holds this component.
func (c Component[T]) Has(eid EntityID) bool {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Has(eid)
}

// Get returns a mutable pointer to eid's component and true, or (nil, false) if eid is absent or
// does not hold this component. Mutating the returned pointer updates the component directly.
func (c Component[T]) Get(eid EntityID) (*T, bool) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Get(eid)
}

// MustGet returns a mutable pointer to eid's component. It panics if eid is absent or does not
// hold this component. Use Get when the component or entity is optional.
func (c Component[T]) MustGet(eid EntityID) *T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	ptr, err := c.s.GetOrErr(eid)
	if err != nil {
		panic(err)
	}

	return ptr
}

// Set attaches val to eid if absent, or replaces eid's existing value in place without changing
// its address, returning a mutable pointer to the stored value. It panics if eid is not alive.
//
// val is stored shallowly: do not attach the same slice backing array, map, or pointer to two
// entities or component fields (clone first), otherwise live and snapshot-restored worlds diverge.
func (c Component[T]) Set(eid EntityID, val T) *T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	ptr, err := c.s.Set(eid, val)
	if err != nil {
		panic(err)
	}

	return ptr
}

// Remove detaches this component from eid, doing nothing if it is already absent on a live entity.
// It panics if eid is not alive.
func (c Component[T]) Remove(eid EntityID) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	if err := c.s.Remove(eid); err != nil {
		panic(err)
	}
}

// All yields every live entity holding this component paired with a mutable pointer to its value,
// in deterministic ascending EntityID index order. Structural mutations during iteration are safe.
func (c Component[T]) All() iter.Seq2[EntityID, *T] {
	return func(yield func(EntityID, *T) bool) {
		if c.s == nil {
			panicZeroHandle[T]("Component")
		}

		c.s.Iter(yield)
	}
}

// Single returns the sole entity and mutable component pointer in this store, or ErrSingleNoResult /
// ErrSingleMultipleResult if the count is not 1.
func (c Component[T]) Single() (EntityID, *T, error) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Single()
}

func (c Component[T]) store() ecs.AnyStore {
	if c.s == nil {
		return nil
	}

	return c.s
}

// Command is a typed, world-bound handle to one registered command queue.
// Obtain a handle from World.RegisterCommand or World.Command.
type Command[T any] struct {
	q *command.TypedQueue[T]
}

// Name returns the command's registered wire name.
func (c Command[T]) Name() string {
	if c.q == nil {
		panicZeroHandle[T]("Command")
	}

	return c.q.Name()
}

// Len returns the number of commands of type T drained for the current tick.
func (c Command[T]) Len() int {
	if c.q == nil {
		panicZeroHandle[T]("Command")
	}

	return len(c.q.Current())
}

// All yields every command of type T received for the current tick in arrival order.
func (c Command[T]) All() iter.Seq[CommandContext[T]] {
	return func(yield func(CommandContext[T]) bool) {
		if c.q == nil {
			panicZeroHandle[T]("Command")
		}

		for _, cmd := range c.q.Current() {
			if !yield(CommandContext[T]{Payload: cmd.Payload, sender: cmd.Sender}) {
				return
			}
		}
	}
}

// Event is a typed, world-bound handle to one registered client-facing event type.
// Obtain a handle from World.RegisterEvent or World.Event.
//
// Broadcast and SendTo serialize evt eagerly when called so subsequent mutations to slices or maps
// in evt cannot affect the wire payload, and unencodable payloads fail immediately at the call site.
type Event[T any] struct {
	world       *World
	name        string
	typ         reflect.Type
	attrs       []metric.AddOption
	dynamicName bool
}

// Name returns the event's registered wire name (empty for events whose Name() is computed per
// instance).
func (e Event[T]) Name() string {
	if e.world == nil {
		panicZeroHandle[T]("Event")
	}

	return e.name
}

// Broadcast enqueues evt for delivery to every open event stream subscribed to it at end of tick.
func (e Event[T]) Broadcast(evt T) {
	if e.world == nil {
		panicZeroHandle[T]("Event")
	}

	e.world.events.Enqueue(event.Event{
		Kind:    event.KindDefault,
		Payload: e.encode(evt),
	})
	e.world.metrics.countEvent(e.world.traceCtx, e.attrs)
}

// SendTo enqueues a targeted event delivered only to the named recipient (a player ID), provided
// they have an open event stream subscribed to it or a pending SendCommandWithReply waiting for it.
// Panics if recipient is empty (use Broadcast for fan-out).
func (e Event[T]) SendTo(recipient string, evt T) {
	if recipient == "" {
		panic("cardinal: Event.SendTo recipient must not be empty (use Broadcast for fan-out)")
	}

	if e.world == nil {
		panicZeroHandle[T]("Event")
	}

	e.world.events.Enqueue(event.Event{
		Kind:      event.KindDefault,
		Payload:   e.encode(evt),
		Recipient: recipient,
	})
	e.world.metrics.countEvent(e.world.traceCtx, e.attrs)
}

func (e Event[T]) encode(evt T) event.EncodedPayload {
	name := e.name
	if e.dynamicName {
		named, ok := any(evt).(schema.Named)
		assert.That(ok, "dynamic event %T does not implement Named", evt)

		name = named.Name()
		if name == "" {
			panic(fmt.Sprintf("cardinal: event %T returned empty Name()", evt))
		}
	}

	data, err := schema.Serialize(evt)
	if err != nil {
		panic(fmt.Sprintf("encode %s: %v", name, err))
	}

	return event.EncodedPayload{
		Name: name,
		Data: data,
		Type: e.typ,
	}
}

// SystemEvent is a typed, world-bound handle to one registered intra-tick system event queue.
// Obtain a handle from World.RegisterSystemEvent or World.SystemEvent.
type SystemEvent[T any] struct {
	world *World
	q     *ecs.SystemEventQueue[T]
}

// Name returns the system event's registered name.
func (s SystemEvent[T]) Name() string {
	if s.q == nil {
		panicZeroHandle[T]("SystemEvent")
	}

	return s.q.Name()
}

// Len returns the number of system events emitted so far in the current tick.
func (s SystemEvent[T]) Len() int {
	if s.q == nil {
		panicZeroHandle[T]("SystemEvent")
	}

	return s.q.Len()
}

// Emit appends evt for systems running later in the current tick.
func (s SystemEvent[T]) Emit(evt T) {
	if s.q == nil {
		panicZeroHandle[T]("SystemEvent")
	}

	s.q.Emit(evt)

	if s.world.systemEventTap != nil {
		s.world.systemEventTap(s.q.Name(), evt)
	}
}

// All yields the system events of type T emitted so far in the current tick, in emission order.
func (s SystemEvent[T]) All() iter.Seq[T] {
	return func(yield func(T) bool) {
		if s.q == nil {
			panicZeroHandle[T]("SystemEvent")
		}

		for _, evt := range s.q.Events() {
			if !yield(evt) {
				return
			}
		}
	}
}

//go:noinline
func panicZeroHandle[T any](kind string) {
	panic(fmt.Sprintf(
		"cardinal: zero %s[%T] handle; obtain one from World.Register%s or World.%s",
		kind, *new(T), kind, kind,
	))
}
