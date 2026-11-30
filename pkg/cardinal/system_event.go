package cardinal

import (
	"iter"
	"math"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/rotisserie/eris"
)

// SystemEvent is a typed, world-bound handle to one registered intra-tick system event queue.
// Obtain a handle from World.RegisterSystemEvent or World.SystemEvent.
type SystemEvent[T any] struct {
	world *World
	q     *systemEventQueue[T]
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

	if s.world != nil && s.world.systemEventTap != nil {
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

func (s SystemEvent[T]) bindFromWorld(w *World, tag string) any {
	if s.q != nil {
		return nil
	}

	rejectHandleTag(tag)

	return w.SystemEvent[T]()
}

// -------------------------------------------------------------------------------------------------
// Internal system event registry and queues
// -------------------------------------------------------------------------------------------------

// systemEventID is a unique identifier for a registered system event type.
type systemEventID = uint32

const maxSystemEventID = math.MaxUint32 - 1

type systemEventManager struct {
	nextID  systemEventID
	catalog map[string]systemEventID
	events  []abstractSystemEventQueue
}

func newSystemEventManager() systemEventManager {
	return systemEventManager{
		nextID:  0,
		catalog: make(map[string]systemEventID),
		events:  make([]abstractSystemEventQueue, 0),
	}
}

func (s *systemEventManager) register[T any](name string) (*systemEventQueue[T], systemEventID, error) {
	if name == "" {
		return nil, 0, eris.New("system event name cannot be empty")
	}

	if seid, exists := s.catalog[name]; exists {
		existing, ok := s.events[seid].(*systemEventQueue[T])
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

func (s *systemEventManager) lookup[T any](name string) (*systemEventQueue[T], error) {
	seid, exists := s.catalog[name]
	if !exists {
		return nil, eris.Wrapf(errSystemEventNotFound, "system event %s", name)
	}

	queue, ok := s.events[seid].(*systemEventQueue[T])
	if !ok {
		return nil, eris.Wrapf(errSystemEventNotFound, "system event %s is registered with a different type", name)
	}

	return queue, nil
}

func (s *systemEventManager) clear() {
	for id := range s.events {
		s.events[id].clear()
		assert.That(s.events[id].Len() == 0, "system events not cleared properly")
	}
}

func (s *systemEventManager) emitAny(name string, evt any) error {
	seid, exists := s.catalog[name]
	if !exists {
		return eris.Wrapf(errSystemEventNotFound, "system event %s", name)
	}

	return s.events[seid].emitAny(evt)
}

type abstractSystemEventQueue interface {
	Len() int
	clear()
	emitAny(evt any) error
}

var _ abstractSystemEventQueue = (*systemEventQueue[struct{}])(nil)

// systemEventQueue stores emitted system events of type T for the current tick.
type systemEventQueue[T any] struct {
	name   string
	events []T
}

func newSystemEventQueue[T any](name string) *systemEventQueue[T] {
	return &systemEventQueue[T]{
		name:   name,
		events: make([]T, 0, initialEventBufferCapacity),
	}
}

// Name returns the registered system event name.
func (s *systemEventQueue[T]) Name() string {
	return s.name
}

// Len returns the number of events emitted so far in the current tick.
func (s *systemEventQueue[T]) Len() int {
	return len(s.events)
}

func (s *systemEventQueue[T]) clear() {
	clear(s.events) // Don't let the reused backing array keep cleared events reachable.
	s.events = s.events[:0]
}

// Events returns the events emitted so far in the current tick, in emission order.
func (s *systemEventQueue[T]) Events() []T {
	return s.events
}

// Emit appends one system event for systems running later in the current tick.
func (s *systemEventQueue[T]) Emit(systemEvent T) {
	s.events = append(s.events, systemEvent)
}

func (s *systemEventQueue[T]) emitAny(evt any) error {
	typed, ok := evt.(T)
	if !ok {
		return eris.Errorf("system event %s expects %T, got %T", s.name, *new(T), evt)
	}

	s.Emit(typed)

	return nil
}
