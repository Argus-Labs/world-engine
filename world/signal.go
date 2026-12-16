package world

import (
	"fmt"
	"iter"
	"reflect"
	"slices"
)

// Signal declares an intra-tick stream from systems to the systems scheduled after them. Signals
// are never persisted and do not cross ticks. It takes External and, with it, From.
func Signal[T any](opts ...Option) Part {
	return signalPart[T]{opts: slices.Clone(opts)}
}

type signalPart[T any] struct {
	opts []Option
}

func (signalPart[T]) part() {}

func (p signalPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, _, err := declare[T](b, module, KindSignal, p.opts)
	if err != nil {
		return err
	}

	sig := &signal[T]{entry: entry}
	b.world.signals = append(b.world.signals, sig)
	b.world.signalsByType[entry.Type] = sig

	if entry.External {
		b.world.inputs[entry.Type] = sig
		b.world.inputs[reflect.PointerTo(entry.Type)] = sig
	}

	return nil
}

// Send appends to a signal stream. A signal is visible to the systems scheduled after the sender,
// once the sender has returned, in schedule order and then send order. Signals do not cross
// ticks.
type Send[T any] struct {
	sig *signal[T]
}

// Send appends v to the stream.
func (s Send[T]) Send(v T) {
	s.sig.items = append(s.sig.items, v)
}

func (Send[T]) bindField(b *systemBinder, field reflect.Value) error {
	sig, err := lookupSignal[T](b.world)
	if err != nil {
		return err
	}

	b.access.addSend(sig.entry)
	b.addSignalOut(sig)
	field.Set(reflect.ValueOf(Send[T]{sig: sig}))

	return nil
}

// Recv reads a signal stream. Reading consumes nothing: every receiver sees the whole stream.
type Recv[T any] struct {
	sig *signal[T]
}

// All yields every visible signal, in schedule order of the senders and then send order.
func (r Recv[T]) All() iter.Seq[T] {
	return func(yield func(T) bool) {
		// The stream may grow while the loop runs, when this system also sends T.
		for i := range r.sig.visible {
			if !yield(r.sig.items[i]) {
				return
			}
		}
	}
}

// Len returns how many signals are visible.
func (r Recv[T]) Len() int {
	return r.sig.visible
}

func (Recv[T]) bindField(b *systemBinder, field reflect.Value) error {
	sig, err := lookupSignal[T](b.world)
	if err != nil {
		return err
	}

	b.access.addRecv(sig.entry)
	field.Set(reflect.ValueOf(Recv[T]{sig: sig}))

	return nil
}

func lookupSignal[T any](s *World) (*signal[T], error) {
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

// SignalsOf returns the signals of type T sent during the most recent tick, in stream order. It is
// for tests and debugging: a signal is not an output of the world.
func SignalsOf[T any](s *World) []T {
	s.ready()

	sig, err := lookupSignal[T](s)
	if err != nil || len(sig.items) == 0 {
		return nil
	}

	return append([]T(nil), sig.items...)
}

// anySignal is a signal stream whose type the caller does not know.
type anySignal interface {
	inputTarget
	outBuffer
	schema() *SchemaEntry
	// publish makes everything sent so far visible to receivers.
	publish()
	reset()
}

// signal is one intra-tick stream. Sends append to items; receivers see items[:visible]. The
// world moves visible forward when a sending system returns, so a signal reaches only the systems
// scheduled after its sender and a system never sees its own sends.
type signal[T any] struct {
	entry   *SchemaEntry
	items   []T
	visible int
}

func (s *signal[T]) schema() *SchemaEntry { return s.entry }
func (s *signal[T]) senders() Senders     { return s.entry.From }
func (s *signal[T]) mark() int            { return len(s.items) }
func (s *signal[T]) publish()             { s.visible = len(s.items) }

func (s *signal[T]) truncate(n int) {
	clear(s.items[n:])
	s.items = s.items[:n]
}

func (s *signal[T]) reset() {
	s.truncate(0)
	s.visible = 0
}

// admit takes a host-injected value. It is visible from the start of the tick.
func (s *signal[T]) admit(_ Identity, body any, _ int) bool {
	v, ok := inputBody[T](body)
	if ok {
		s.items = append(s.items, v)
		s.visible = len(s.items)
	}

	return ok
}
