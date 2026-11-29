package command

import (
	"context"
	"sync"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rotisserie/eris"
	"go.opentelemetry.io/otel/trace"
)

// Queue defines the interface for command queuing operations.
// It provides methods to enqueue commands and drain all queued commands.
type Queue interface {
	Enqueue(context.Context, *iscv1.Command, Sender) error
	Drain(target *[]Command)
	ClearCurrent()
	Len() int
	Zero() any
}

// TypedCommand is one decoded command payload paired with its sender.
type TypedCommand[T any] struct {
	Payload T
	Sender  Sender
}

// initialQueueCapacity is the starting capacity of queue.
const initialQueueCapacity = 1024

// TypedQueue is a generic unbounded queue for a single command type T. It decodes MessagePack
// directly into T and keeps the current tick's drained commands in a concrete typed slice so
// readers iterate without map lookups or interface assertions.
type TypedQueue[T any] struct {
	name    string
	pending []Command
	typed   []TypedCommand[T]
	drained []TypedCommand[T]
	mu      sync.Mutex
}

// NewTypedQueue creates a typed command queue registered under name.
func NewTypedQueue[T any](name string) *TypedQueue[T] {
	schema.Register[T]()

	return &TypedQueue[T]{
		name:    name,
		pending: make([]Command, 0, initialQueueCapacity),
		typed:   make([]TypedCommand[T], 0, initialQueueCapacity),
		drained: make([]TypedCommand[T], 0, initialCommandBufferCapacity),
	}
}

// NewQueue creates a new command queue with an initial buffer capacity, resolving T's name via
// schema.TypeName.
func NewQueue[T any]() Queue {
	name, err := schema.TypeName[T]()
	if err != nil {
		panic(err)
	}

	return NewTypedQueue[T](name)
}

// Enqueue validates and adds a command to the queue. It performs type checking to ensure the
// command matches the expected name, unmarshals the command payload, and appends it to the queue.
func (q *TypedQueue[T]) Enqueue(ctx context.Context, cmd *iscv1.Command, sender Sender) error {
	if cmd.GetName() != q.name {
		return eris.Errorf("mismatched command name, expected %s, actual %s", q.name, cmd.GetName())
	}

	var payload T
	if err := schema.Deserialize(cmd.GetPayload(), &payload); err != nil {
		return eris.Wrapf(err, "failed to decode command payload for %q", q.name)
	}

	q.mu.Lock()
	q.pending = append(q.pending, Command{
		Name:    cmd.GetName(),
		Address: cmd.GetAddress(),
		Sender:  sender,
		Payload: payload,
		Span:    trace.SpanContextFromContext(ctx),
	})
	q.typed = append(q.typed, TypedCommand[T]{
		Payload: payload,
		Sender:  sender,
	})
	q.mu.Unlock()

	return nil
}

// Drain moves all queued commands into the current tick buffer and appends them to target.
func (q *TypedQueue[T]) Drain(target *[]Command) {
	clear(q.drained)
	q.drained = q.drained[:0]

	q.mu.Lock()
	defer q.mu.Unlock()

	*target = append(*target, q.pending...)
	q.drained = append(q.drained, q.typed...)

	// Zero the drained slots so the reused backing arrays don't keep processed payloads reachable.
	clear(q.pending)
	q.pending = q.pending[:0]
	clear(q.typed)
	q.typed = q.typed[:0]
}

// ClearCurrent drops the current tick's drained commands so GC can reclaim their payloads.
func (q *TypedQueue[T]) ClearCurrent() {
	clear(q.drained)
	q.drained = q.drained[:0]
}

// Current returns the commands drained for the current tick.
func (q *TypedQueue[T]) Current() []TypedCommand[T] {
	return q.drained
}

// Name returns the registered command name.
func (q *TypedQueue[T]) Name() string {
	return q.name
}

// Len returns the number of commands waiting in the incoming queue.
func (q *TypedQueue[T]) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()

	return len(q.pending)
}

// Zero returns a zero-value payload for the queue's command type.
func (q *TypedQueue[T]) Zero() any {
	var zero T
	return zero
}
