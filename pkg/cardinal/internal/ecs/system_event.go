package ecs

import (
	"math"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
	"github.com/rotisserie/eris"
)

// SystemEventID is a unique identifier for a registered system event type.
type SystemEventID = uint32

const maxSystemEventID = math.MaxUint32 - 1

// SystemEvent is the optional interface for system events that provide a custom name.
type SystemEvent = schema.Named

type systemEventManager struct {
	nextID  SystemEventID
	catalog map[string]SystemEventID
	events  []abstractSystemEventQueue
}

func newSystemEventManager() systemEventManager {
	return systemEventManager{
		nextID:  0,
		catalog: make(map[string]SystemEventID),
		events:  make([]abstractSystemEventQueue, 0),
	}
}

func (s *systemEventManager) register[T any](name string) (*SystemEventQueue[T], SystemEventID, error) {
	if name == "" {
		return nil, 0, eris.New("system event name cannot be empty")
	}

	if seid, exists := s.catalog[name]; exists {
		existing, ok := s.events[seid].(*SystemEventQueue[T])
		if !ok {
			return nil, 0, eris.Errorf("system event %s already registered with a different type", name)
		}

		return existing, seid, nil
	}

	if s.nextID > maxSystemEventID {
		return nil, 0, eris.New("max number of system events exceeded")
	}

	seid := s.nextID
	s.catalog[name] = seid
	queue := newSystemEventQueue[T](name)
	s.events = append(s.events, queue)
	s.nextID++
	assert.That(int(s.nextID) == len(s.events), "system event id doesn't match number of system events")

	return queue, seid, nil
}

func (s *systemEventManager) lookup[T any](name string) (*SystemEventQueue[T], error) {
	seid, exists := s.catalog[name]
	if !exists {
		return nil, eris.Wrapf(ErrSystemEventNotFound, "system event %s", name)
	}

	queue, ok := s.events[seid].(*SystemEventQueue[T])
	if !ok {
		return nil, eris.Wrapf(ErrSystemEventNotFound, "system event %s is registered with a different type", name)
	}

	return queue, nil
}

func (s *systemEventManager) clear() {
	for id := range s.events {
		s.events[id].clear()
		assert.That(s.events[id].Len() == 0, "system events not cleared properly")
	}
}

// RegisterSystemEvent registers system event type T and returns its typed queue handle.
// Re-registering the same type returns the existing queue.
func (w *World) RegisterSystemEvent[T any]() (*SystemEventQueue[T], error) {
	name, err := schema.TypeName[T]()
	if err != nil {
		return nil, err
	}

	queue, _, err := w.systemEvents.register[T](name)

	return queue, err
}

// SystemEventQueue returns the typed queue handle for an already-registered system event type T.
func (w *World) SystemEventQueue[T any]() (*SystemEventQueue[T], error) {
	name, err := schema.TypeName[T]()
	if err != nil {
		return nil, err
	}

	return w.systemEvents.lookup[T](name)
}

// -------------------------------------------------------------------------------------------------
// System Event Queues
// -------------------------------------------------------------------------------------------------

type abstractSystemEventQueue interface {
	Len() int
	clear()
}

var _ abstractSystemEventQueue = (*SystemEventQueue[struct{}])(nil)

// SystemEventQueue stores emitted system events of type T for the current tick.
type SystemEventQueue[T any] struct {
	name   string
	events []T
}

func newSystemEventQueue[T any](name string) *SystemEventQueue[T] {
	const initialEventBufferCapacity = 128

	return &SystemEventQueue[T]{
		name:   name,
		events: make([]T, 0, initialEventBufferCapacity),
	}
}

// Name returns the registered system event name.
func (s *SystemEventQueue[T]) Name() string {
	return s.name
}

// Len returns the number of events emitted so far in the current tick.
func (s *SystemEventQueue[T]) Len() int {
	return len(s.events)
}

func (s *SystemEventQueue[T]) clear() {
	clear(s.events) // Don't let the reused backing array keep cleared events reachable.
	s.events = s.events[:0]
}

// Events returns the events emitted so far in the current tick, in emission order.
func (s *SystemEventQueue[T]) Events() []T {
	return s.events
}

// Emit appends one system event for systems running later in the current tick.
func (s *SystemEventQueue[T]) Emit(systemEvent T) {
	s.events = append(s.events, systemEvent)
}
