package cardinal

import (
	"fmt"
	"iter"
	"reflect"
)

type anySignal interface {
	name() string
	elemType() reflect.Type
	beginTick()
	clearTick()
}

type anySignalOut interface {
	savepointMark() int
	rollbackTo(mark int)
	flushToSignal()
	discard()
}

type signal[T any] struct {
	wireName string
	goType   reflect.Type
	pending  []T
	items    []T
}

func newSignal[T any](wireName string) *signal[T] {
	return &signal[T]{
		wireName: wireName,
		goType:   reflect.TypeFor[T](),
		pending:  make([]T, 0, 16),
		items:    make([]T, 0, 32),
	}
}

func (s *signal[T]) name() string           { return s.wireName }
func (s *signal[T]) elemType() reflect.Type { return s.goType }

func (s *signal[T]) beginTick() {
	s.items = append(s.items[:0], s.pending...)
	s.pending = s.pending[:0]
}

func (s *signal[T]) clearTick() { s.items = s.items[:0] }

// signalOut is a per-system send buffer for signal T.
// Writing to a private buffer during a wave allows adjacent systems sending the same
// signal type to execute in parallel; wave flush merges buffers in manifest order.
type signalOut[T any] struct {
	target *signal[T]
	buf    []T
}

func (o *signalOut[T]) send(v T) {
	o.buf = append(o.buf, v)
}

func (o *signalOut[T]) savepointMark() int {
	return len(o.buf)
}

func (o *signalOut[T]) rollbackTo(mark int) {
	o.buf = o.buf[:mark]
}

func (o *signalOut[T]) flushToSignal() {
	if len(o.buf) == 0 {
		return
	}

	o.target.items = append(o.target.items, o.buf...)
	o.buf = o.buf[:0]
}

func (o *signalOut[T]) discard() {
	o.buf = o.buf[:0]
}

// Send appends intra-tick signals of type T for downstream systems in the same tick.
// Signals are ephemeral and cleared when the tick ends.
type Send[T any] struct {
	out *signalOut[T]
}

// Send enqueues v onto the signal stream for downstream systems in this tick.
func (s Send[T]) Send(v T) {
	s.out.send(v)
}

func (Send[T]) bindField(b *systemBinder, field reflect.Value) error {
	sig, err := lookupSignal[T](b.shard)
	if err != nil {
		return err
	}

	out := &signalOut[T]{target: sig, buf: make([]T, 0, 16)}
	b.access.addSignalSend(sig.goType)
	b.signalOuts = append(b.signalOuts, out)
	field.Set(reflect.ValueOf(Send[T]{out: out}))

	return nil
}

// Recv reads intra-tick signals of type T emitted earlier in the same tick.
// Reading is non-destructive, so multiple downstream systems can read the same signal concurrently.
type Recv[T any] struct {
	sig *signal[T]
}

// All yields every signal of type T emitted earlier in the current tick, in emission order.
func (r Recv[T]) All() iter.Seq[T] {
	return func(yield func(T) bool) {
		for _, item := range r.sig.items {
			if !yield(item) {
				return
			}
		}
	}
}

// Len returns how many signals of type T are currently visible.
func (r Recv[T]) Len() int {
	return len(r.sig.items)
}

func (Recv[T]) bindField(b *systemBinder, field reflect.Value) error {
	sig, err := lookupSignal[T](b.shard)
	if err != nil {
		return err
	}

	b.access.addRead(resourceKey{kind: resSignal, typ: sig.goType})
	field.Set(reflect.ValueOf(Recv[T]{sig: sig}))

	return nil
}

func lookupSignal[T any](s *Shard) (*signal[T], error) {
	goType := reflect.TypeFor[T]()

	raw, ok := s.signalsByType[goType]
	if !ok {
		return nil, fmt.Errorf("%w: signal %s", ErrUndeclaredType, goType.String())
	}

	sig, ok := raw.(*signal[T])
	if !ok {
		return nil, fmt.Errorf("%w: signal %s type mismatch", ErrInvalidType, goType.String())
	}

	return sig, nil
}
