package cardinal

import (
	"iter"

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
	rejectHandleTag(tag)

	if s.q != nil {
		requireSameWorld(s.world == w)

		return nil
	}

	return w.SystemEvent[T]()
}

// -------------------------------------------------------------------------------------------------
// Internal system event registry and queues
// -------------------------------------------------------------------------------------------------

// systemEventManager holds every registered system event queue by name.
type systemEventManager struct {
	queues map[string]abstractSystemEventQueue
}

func newSystemEventManager() systemEventManager {
	return systemEventManager{queues: make(map[string]abstractSystemEventQueue)}
}

func (s *systemEventManager) register[T any](name string) (*systemEventQueue[T], error) {
	if name == "" {
		return nil, eris.New("system event name cannot be empty")
	}

	if existing, exists := s.queues[name]; exists {
		queue, ok := existing.(*systemEventQueue[T])
		if !ok {
			return nil, eris.Errorf("system event %s already registered with a different type", name)
		}

		return queue, nil
	}

	queue := newSystemEventQueue[T](name)
	s.queues[name] = queue

	return queue, nil
}

func (s *systemEventManager) lookup[T any](name string) (*systemEventQueue[T], error) {
	existing, exists := s.queues[name]
	if !exists {
		return nil, eris.Wrapf(errSystemEventNotFound, "system event %s", name)
	}

	queue, ok := existing.(*systemEventQueue[T])
	if !ok {
		return nil, eris.Wrapf(errSystemEventNotFound, "system event %s is registered with a different type", name)
	}

	return queue, nil
}

func (s *systemEventManager) clear() {
	for _, queue := range s.queues {
		queue.clear()
		assert.That(queue.Len() == 0, "system events not cleared properly")
	}
}

func (s *systemEventManager) emitAny(name string, evt any) error {
	queue, exists := s.queues[name]
	if !exists {
		return eris.Wrapf(errSystemEventNotFound, "system event %s", name)
	}

	return queue.emitAny(evt)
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

// -------------------------------------------------------------------------------------------------
// Registration
// -------------------------------------------------------------------------------------------------

// RegisterSystemEvent registers an intra-tick system event type before world startup and returns
// its typed SystemEvent[T] handle. Registering the same type again returns the same handle.
// Implementing Named is optional; when omitted, T's Go type name is used.
func (w *World) RegisterSystemEvent[T any]() SystemEvent[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register system event %T", *new(T)))
	}

	q, err := w.systemEvents.register[T](name)
	if err != nil {
		panic(eris.Wrapf(err, "failed to register system event %T", *new(T)))
	}

	return SystemEvent[T]{world: w, q: q}
}

// SystemEvent returns the typed handle for an already-registered system event type T. It panics if
// T was not registered with RegisterSystemEvent.
func (w *World) SystemEvent[T any]() SystemEvent[T] {
	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "system event %T is not registered; call RegisterSystemEvent before StartGame",
			*new(T)))
	}

	q, err := w.systemEvents.lookup[T](name)
	if err != nil {
		panic(eris.Wrapf(err, "system event %T is not registered; call RegisterSystemEvent before StartGame",
			*new(T)))
	}

	return SystemEvent[T]{world: w, q: q}
}

var errSystemEventNotFound = eris.New("system event is not registered")
