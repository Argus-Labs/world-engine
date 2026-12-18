package world

import (
	"reflect"
)

// Event emits outbound messages of one type to clients. Create one with [NewEvent] inside a
// [Factory]. Every event of every type a tick emits goes into one list, in emission order:
// [ChangeSet.Events]. An event is encoded when it is emitted, so reusing the value afterwards (a
// scratch slice refilled each tick, say) changes nothing already emitted.
//
// Events leave the world only from a tick that commits. One emitted inside [World.Do] or a
// restore hook is dropped.
type Event[T any] struct {
	entry *SchemaEntry
	w     *World
}

// NewEvent registers an event of T under the wire name name.
func NewEvent[T any](reg *Registry, name string) Event[T] {
	return Event[T]{entry: register[T](reg, name, KindEvent, nil), w: reg.w}
}

// Broadcast emits ev to every client.
func (ev Event[T]) Broadcast(ctx *Context, msg T) {
	ev.emit(ctx, EmittedEvent{Audience: AudienceBroadcast}, &msg)
}

// To emits ev to the clients of one identity.
func (ev Event[T]) To(ctx *Context, target Identity, msg T) {
	ev.emit(ctx, EmittedEvent{Audience: AudienceIdentity, Target: target}, &msg)
}

// About emits ev to the clients that can see entity.
func (ev Event[T]) About(ctx *Context, entity Entity, msg T) {
	ev.emit(ctx, EmittedEvent{Audience: AudienceEntity, Entity: entity}, &msg)
}

func (ev Event[T]) emit(ctx *Context, out EmittedEvent, msg *T) {
	w := ev.w
	ctx.w.checkWritable("Event")

	out.Entry = ev.entry
	out.Payload = encodeScratch(w, ev.entry, msg)
	out.Value = w.valueOf(ev.entry, out.Payload)
	w.events = append(w.events, out)
}

// AudienceKind says who an event is for.
type AudienceKind uint8

// Audiences.
const (
	// AudienceBroadcast: every client.
	AudienceBroadcast AudienceKind = iota
	// AudienceIdentity: the clients of EmittedEvent.Target.
	AudienceIdentity
	// AudienceEntity: the clients that can see EmittedEvent.Entity.
	AudienceEntity
)

// String returns the lower-case audience label.
func (a AudienceKind) String() string {
	switch a {
	case AudienceBroadcast:
		return "broadcast"
	case AudienceIdentity:
		return "identity"
	case AudienceEntity:
		return "entity"
	default:
		return unknownLabel
	}
}

// EmittedEvent is one event a tick emitted.
type EmittedEvent struct {
	Entry    *SchemaEntry
	Audience AudienceKind
	// Target is the identity an AudienceIdentity event is for.
	Target Identity
	// Entity is the entity an AudienceEntity event is about.
	Entity Entity
	// Payload is the event encoded with its type's codec. It is valid until the next Tick, Do or
	// Load.
	Payload []byte
	// Value is a copy of the event, set only when no codec is bound for its type.
	Value any
}

// EventsOf returns the events of type T a ChangeSet lists, in emission order.
func EventsOf[T any](changes ChangeSet) []T {
	goType := reflect.TypeFor[T]()

	var out []T

	for _, ev := range changes.Events {
		if ev.Entry.Type == goType {
			out = append(out, decode[T](ev.Entry, ev.Payload))
		}
	}

	return out
}

// encodeScratch encodes *v into the tick's scratch arena, which the next Tick, Do or Load reuses.
func encodeScratch[T any](w *World, entry *SchemaEntry, v *T) []byte {
	start := len(w.arena)
	w.arena = encode(entry, w.arena, v)

	return w.arena[start:len(w.arena):len(w.arena)]
}

// valueOf returns a copy of the value payload encodes, when no codec is bound for entry, or nil.
func (w *World) valueOf(entry *SchemaEntry, payload []byte) any {
	if entry.codec != nil {
		return nil
	}

	v, err := boxed(entry, payload)
	if err != nil {
		panic("world: " + entry.Name + ": decoding what its codec encoded: " + err.Error())
	}

	return v
}
