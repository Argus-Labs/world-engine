package event

import (
	"context"
	"math"
	"sync"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
	"github.com/rotisserie/eris"
)

// Event represents an event emitted from a system.
type Event struct {
	Kind      Kind     // The event kind
	Payload   any      // The event payload itself
	Recipient string   // Empty recipient means broadcast to all matching subscribers; non-empty targets a single user
	Audience  Audience // Narrows the recipients of a default event; nil keeps the default delivery
}

// Audience narrows who receives a default event. It is asked at dispatch, on the tick goroutine
// and with no lock held, once for each recipient the event would otherwise reach.
type Audience interface {
	// Admits reports whether player may receive the event on stream, the open stream it would be
	// written to. stream is nil when the player is waiting for the event as a command's reply.
	Admits(player string, stream Stream) bool
}

// Stream is an open event stream an Audience is asked about. An audience only compares streams
// for identity. Cardinal's stream subscriber is the one implementation.
type Stream interface {
	EventStream()
}

// Payload is the interface all default event payloads must implement.
type Payload interface {
	schema.Serializable
}

// Kind is a type that represents the kind of event.
type Kind uint8

const (
	KindDefault           Kind = 0 // The default event type
	KindInterShardCommand Kind = 1 // Inter-shard commands
	KindSync              Kind = 2 // Sync log items: commits, then reader opens and closes
)

// Handler is a function called to handle emitted events. ctx carries the dispatching tick's span.
type Handler func(context.Context, Event) error

// initialCommandBufferCapacity is the starting capacity of command buffers.
const initialEventBufferCapacity = 128

// Manager manages event registration, stores events emitted by systems, and dispatches their
// handlers at the end of every tick.
type Manager struct {
	handlers []Handler  // Event handlers, indexed by event kind
	channel  chan Event // Channel for collecting events emitted by systems
	buffer   []Event    // Overflow buffer for when channel is full
	mu       sync.Mutex // Mutex for buffer access during flush
}

// NewManager creates a new event manager with a non-zero channel capacity.
func NewManager(channelCapacity int) Manager {
	assert.That(channelCapacity > 0, "channel capacity must be greater than 0")

	return Manager{
		handlers: make([]Handler, math.MaxUint8+1),
		channel:  make(chan Event, channelCapacity),
		buffer:   make([]Event, 0, initialEventBufferCapacity),
	}
}

// Enqueue enqueues an event into the eventManager.
// If the channel is full, it flushes the channel to the overflow buffer and retries.
func (m *Manager) Enqueue(event Event) {
	for {
		select {
		case m.channel <- event:
			return
		default:
			m.flush()
		}
	}
}

// flush drains the channel into the buffer. Called when channel is full.
func (m *Manager) flush() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for {
		select {
		case event := <-m.channel:
			m.buffer = append(m.buffer, event)
		default:
			return
		}
	}
}

// Clear discards all pending events from the channel and buffer.
func (m *Manager) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for {
		select {
		case <-m.channel:
		default:
			clear(m.buffer)
			m.buffer = m.buffer[:0]

			return
		}
	}
}

// Dispatch loops through emitted events and calls their handler functions based on the event kind.
// Returns all errors collected from handlers.
func (m *Manager) Dispatch(ctx context.Context) error {
	m.flush()

	m.mu.Lock()
	defer m.mu.Unlock()

	var errs []error

	for _, event := range m.buffer {
		handler := m.handlers[event.Kind]
		if err := handler(ctx, event); err != nil {
			errs = append(errs, err)
		}
	}

	// Clear the buffer after processing. Zero it first so the reused backing array doesn't keep
	// dispatched payloads reachable.
	clear(m.buffer)
	m.buffer = m.buffer[:0]

	if len(errs) > 0 {
		return eris.Errorf("event dispatch encountered %d error(s): %v", len(errs), errs)
	}

	return nil
}

// RegisterHandler registers the handler function for a specific event kind.
func (m *Manager) RegisterHandler(kind Kind, fn Handler) {
	m.handlers[kind] = fn
}
