package world

import (
	"fmt"
	"reflect"
	"slices"
	"unsafe"
)

// Event declares an outbound message, sent only if the tick commits. It takes About and To.
func Event[T any](opts ...Option) Part {
	return eventPart[T]{opts: slices.Clone(opts)}
}

type eventPart[T any] struct {
	opts []Option
}

func (eventPart[T]) part() {}

func (p eventPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, _, err := declare[T](b, module, KindEvent, p.opts)
	if err != nil {
		return err
	}

	stream := &eventStream[T]{entry: entry}
	b.world.events = append(b.world.events, stream)
	b.world.eventsByType[entry.Type] = stream

	return nil
}

// EventBatch holds the events of one type emitted by a committed tick, in emission order.
type EventBatch struct {
	Name  string
	Entry *SchemaEntry
	// Count is the number of events in the batch.
	Count int

	base unsafe.Pointer
	size uintptr
}

// At returns a pointer to event i, whose type is Entry.Type. It is for reading only, and is valid
// until the next tick.
func (b EventBatch) At(i int) unsafe.Pointer {
	if i < 0 || i >= b.Count {
		panic("world: EventBatch.At: index out of range")
	}

	return unsafe.Add(b.base, uintptr(i)*b.size)
}

// Values boxes the events as a []any. It allocates; encoders should use At.
func (b EventBatch) Values() []any {
	out := make([]any, b.Count)
	for i := range out {
		out[i] = reflect.NewAt(b.Entry.Type, b.At(i)).Elem().Interface()
	}

	return out
}

// EventsOf returns the events of type T in a ChangeSet, or nil when it holds none. The slice
// aliases the ChangeSet: copy it to keep it past the next tick.
func EventsOf[T any](changes ChangeSet) []T {
	goType := reflect.TypeFor[T]()

	for _, batch := range changes.Events {
		if batch.Entry.Type == goType {
			return unsafe.Slice((*T)(batch.base), batch.Count)
		}
	}

	return nil
}

// Emit publishes outbound events. They leave the world only if the tick commits.
type Emit[T any] struct {
	stream *eventStream[T]
}

// Send stages v to be emitted when the tick commits.
func (e Emit[T]) Send(v T) {
	e.stream.items = append(e.stream.items, v)
}

func (Emit[T]) bindField(b *systemBinder, field reflect.Value) error {
	goType := reflect.TypeFor[T]()

	raw, ok := b.world.eventsByType[goType]
	if !ok {
		return fmt.Errorf("%w: event %s", ErrUndeclaredType, goType.String())
	}

	stream, ok := raw.(*eventStream[T])
	if !ok {
		return fmt.Errorf("%w: event %s type mismatch", ErrInvalidType, goType.String())
	}

	b.access.addEmit(stream.entry)
	b.addOut(stream)
	field.Set(reflect.ValueOf(Emit[T]{stream: stream}))

	return nil
}

// anyEventStream is an event stream whose type the caller does not know.
type anyEventStream interface {
	outBuffer
	schema() *SchemaEntry
	batch() (EventBatch, bool)
}

// eventStream collects one event type for the running tick. Systems run one after another, so
// appending as they emit gives schedule order and then emission order.
type eventStream[T any] struct {
	entry *SchemaEntry
	items []T
}

func (e *eventStream[T]) schema() *SchemaEntry { return e.entry }
func (e *eventStream[T]) mark() int            { return len(e.items) }

func (e *eventStream[T]) truncate(n int) {
	clear(e.items[n:])
	e.items = e.items[:n]
}

func (e *eventStream[T]) batch() (EventBatch, bool) {
	if len(e.items) == 0 {
		return EventBatch{}, false
	}

	return EventBatch{
		Name:  e.entry.Name,
		Entry: e.entry,
		Count: len(e.items),
		base:  unsafe.Pointer(unsafe.SliceData(e.items)),
		size:  unsafe.Sizeof(e.items[0]),
	}, true
}
