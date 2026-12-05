package cardinal

import (
	"fmt"
	"reflect"
)

type anyEventStream interface {
	name() string
	elemType() reflect.Type
	beginTick()
	commitTick() (EventBatch, bool)
	rollbackTick()
}

type anyEmitOut interface {
	savepointMark() int
	rollbackTo(mark int)
	flushToStream()
	discard()
}

type eventStream[T any] struct {
	wireName  string
	goType    reflect.Type
	about     func(T) Entity
	staged    []T
	committed []T
}

func newEventStream[T any](wireName string, about func(T) Entity) *eventStream[T] {
	return &eventStream[T]{
		wireName:  wireName,
		goType:    reflect.TypeFor[T](),
		about:     about,
		staged:    make([]T, 0, 16),
		committed: make([]T, 0, 16),
	}
}

func (e *eventStream[T]) name() string           { return e.wireName }
func (e *eventStream[T]) elemType() reflect.Type { return e.goType }

func (e *eventStream[T]) beginTick() {
	e.staged = e.staged[:0]
}

func (e *eventStream[T]) commitTick() (EventBatch, bool) {
	e.committed = append(e.committed[:0], e.staged...)
	e.staged = e.staged[:0]

	if len(e.committed) == 0 {
		return EventBatch{}, false
	}

	return EventBatch{
		Name:  e.wireName,
		Count: len(e.committed),
		boxFn: e.boxCommitted,
	}, true
}

func (e *eventStream[T]) boxCommitted() []any {
	boxed := make([]any, len(e.committed))
	for i, ev := range e.committed {
		boxed[i] = ev
	}

	return boxed
}

func (e *eventStream[T]) rollbackTick() {
	e.staged = e.staged[:0]
}

// emitOut is a per-system event buffer merged in manifest order when the wave finishes.
type emitOut[T any] struct {
	stream *eventStream[T]
	buf    []T
}

func (o *emitOut[T]) send(v T) {
	o.buf = append(o.buf, v)
}

func (o *emitOut[T]) savepointMark() int {
	return len(o.buf)
}

func (o *emitOut[T]) rollbackTo(mark int) {
	o.buf = o.buf[:mark]
}

func (o *emitOut[T]) flushToStream() {
	if len(o.buf) == 0 {
		return
	}

	o.stream.staged = append(o.stream.staged, o.buf...)
	o.buf = o.buf[:0]
}

func (o *emitOut[T]) discard() {
	o.buf = o.buf[:0]
}

// Emit publishes outbound events of type T. Events leave the shard only when the tick commits.
type Emit[T any] struct {
	out *emitOut[T]
}

// Send stages v to be emitted when the current tick commits.
func (e Emit[T]) Send(v T) {
	e.out.send(v)
}

func (Emit[T]) bindField(b *systemBinder, field reflect.Value) error {
	goType := reflect.TypeFor[T]()

	raw, ok := b.shard.eventsByType[goType]
	if !ok {
		return fmt.Errorf("%w: event %s", ErrUndeclaredType, goType.String())
	}

	stream, ok := raw.(*eventStream[T])
	if !ok {
		return fmt.Errorf("%w: event %s type mismatch", ErrInvalidType, goType.String())
	}

	out := &emitOut[T]{stream: stream, buf: make([]T, 0, 16)}
	b.emitOuts = append(b.emitOuts, out)
	field.Set(reflect.ValueOf(Emit[T]{out: out}))

	return nil
}
