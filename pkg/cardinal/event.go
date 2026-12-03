package cardinal

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"sync"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/rotisserie/eris"
	"go.opentelemetry.io/otel/metric"
)

// Event is a typed, world-bound handle to one registered client-facing event type.
// Obtain a handle from World.RegisterEvent or World.Event.
//
// Broadcast and SendTo serialize evt eagerly when called so subsequent mutations to slices or maps
// in evt cannot affect the wire payload, and unencodable payloads fail immediately at the call site.
type Event[T any] struct {
	world       *World
	name        string
	typ         reflect.Type
	attrs       []metric.AddOption
	dynamicName bool
}

// Name returns the event's registered wire name (empty for events whose Name() is computed per
// instance).
func (e Event[T]) Name() string {
	if e.world == nil {
		panicZeroHandle[T]("Event")
	}

	return e.name
}

// Broadcast enqueues evt for delivery to every open event stream subscribed to it at end of tick.
func (e Event[T]) Broadcast(evt T) {
	if e.world == nil {
		panicZeroHandle[T]("Event")
	}

	e.world.events.enqueue(eventRecord{
		kind:    eventKindDefault,
		payload: e.encode(evt),
	})
	e.world.metrics.countEvent(e.world.traceCtx, e.attrs)
}

// SendTo enqueues a targeted event delivered only to the recipient player, provided
// they have an open event stream subscribed to it or a pending SendCommandWithReply waiting for its
// name. To answer one command's request, use CommandContext.Reply instead.
// Panics if recipient is empty (use Broadcast for fan-out).
func (e Event[T]) SendTo(recipient PlayerID, evt T) {
	if recipient == "" {
		panic("cardinal: Event.SendTo recipient must not be empty (use Broadcast for fan-out)")
	}

	if e.world == nil {
		panicZeroHandle[T]("Event")
	}

	e.world.events.enqueue(eventRecord{
		kind:      eventKindDefault,
		payload:   e.encode(evt),
		recipient: recipient,
	})
	e.world.metrics.countEvent(e.world.traceCtx, e.attrs)
}

// reply enqueues evt for recipient as the reply to one command. waiter is the command's
// SendCommandWithReply request, or nil. The first reply takes the waiter off the event-name
// matching at once, so no event dispatched before it in this tick can take it, and answers it at
// dispatch; a later reply to the same command reaches only the player's stream.
func (e Event[T]) reply(recipient PlayerID, waiter *replyWaiter, evt T) {
	if e.world == nil {
		panicZeroHandle[T]("Event")
	}

	if waiter != nil {
		if waiter.replied {
			waiter = nil
		} else {
			waiter.replied = true
			e.world.service.unarmReplyWaiter(waiter)
		}
	}

	e.world.events.enqueue(eventRecord{
		kind:      eventKindDefault,
		payload:   e.encode(evt),
		recipient: recipient,
		reply:     true,
		answers:   waiter,
	})
	e.world.metrics.countEvent(e.world.traceCtx, e.attrs)
}

func (e Event[T]) bindFromWorld(w *World, tag string) any {
	rejectHandleTag(tag)

	if e.world != nil {
		requireSameWorld(e.world == w)

		return nil
	}

	return w.Event[T]()
}

func (e Event[T]) encode(evt T) encodedEventPayload {
	name := e.name
	if e.dynamicName {
		named, ok := any(evt).(Named)
		assert.That(ok, "dynamic event %T does not implement Named", evt)

		name = named.Name()
		if name == "" {
			panic(fmt.Sprintf("cardinal: event %T returned empty Name()", evt))
		}
	}

	data, err := serializeValue(evt)
	if err != nil {
		panic(fmt.Sprintf("encode %s: %v", name, err))
	}

	return encodedEventPayload{
		name: name,
		data: data,
		typ:  e.typ,
	}
}

// -------------------------------------------------------------------------------------------------
// Internal event queue and dispatch manager
// -------------------------------------------------------------------------------------------------

// encodedEventPayload holds a MessagePack payload encoded at the moment Broadcast, SendTo, or
// SendToShard was called. Freezing bytes eagerly prevents subsequent mutations to caller slices or
// maps from reaching the wire or TestWorld assertions.
type encodedEventPayload struct {
	name    string
	data    []byte
	typ     reflect.Type
	address *micro.ServiceAddress
}

// eventRecord represents an event emitted from a system.
type eventRecord struct {
	kind      eventKind
	payload   encodedEventPayload
	recipient PlayerID // Empty means broadcast to all matching subscribers; non-empty targets one player

	// A reply, sent with CommandContext.Reply, resolves only answers (its command's request, if
	// any); it never resolves a waiter by event name.
	reply   bool
	answers *replyWaiter
}

type eventKind uint8

const (
	eventKindDefault           eventKind = 0 // Default client-facing event
	eventKindInterShardCommand eventKind = 1 // Outgoing inter-shard command
)

type eventHandler func(context.Context, eventRecord) error

const initialEventBufferCapacity = 128

// eventManager collects events emitted by systems and dispatches their handlers at end of tick.
type eventManager struct {
	handlers []eventHandler
	channel  chan eventRecord
	buffer   []eventRecord
	mu       sync.Mutex
}

func newEventManager(channelCapacity int) eventManager {
	assert.That(channelCapacity > 0, "channel capacity must be greater than 0")

	return eventManager{
		handlers: make([]eventHandler, math.MaxUint8+1),
		channel:  make(chan eventRecord, channelCapacity),
		buffer:   make([]eventRecord, 0, initialEventBufferCapacity),
	}
}

func (m *eventManager) enqueue(evt eventRecord) {
	for {
		select {
		case m.channel <- evt:
			return
		default:
			m.flush()
		}
	}
}

func (m *eventManager) flush() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for {
		select {
		case evt := <-m.channel:
			m.buffer = append(m.buffer, evt)
		default:
			return
		}
	}
}

func (m *eventManager) clear() {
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

func (m *eventManager) dispatch(ctx context.Context) error {
	m.flush()

	m.mu.Lock()
	defer m.mu.Unlock()

	var errs []error

	for _, evt := range m.buffer {
		handler := m.handlers[evt.kind]
		if err := handler(ctx, evt); err != nil {
			errs = append(errs, err)
		}
	}

	clear(m.buffer)
	m.buffer = m.buffer[:0]

	if len(errs) > 0 {
		return eris.Errorf("event dispatch encountered %d error(s): %v", len(errs), errs)
	}

	return nil
}

func (m *eventManager) registerHandler(kind eventKind, fn eventHandler) {
	m.handlers[kind] = fn
}

// -------------------------------------------------------------------------------------------------
// Registration
// -------------------------------------------------------------------------------------------------

type registeredEventMeta struct {
	name        string
	attrs       []metric.AddOption
	dynamicName bool
}

// RegisterEvent registers a client-facing event type before world startup and returns its typed
// Event[T] handle. Registering the same type again returns the same handle.
// Implementing Named is optional; when omitted, T's bare Go type name is used on the wire (so
// renaming the Go type renames the wire event unless Named is implemented). Registration panics on
// wire-name collisions with a different type or if T contains unserializable fields.
func (w *World) RegisterEvent[T any]() Event[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	name, err := eventTypeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register event %T", *new(T)))
	}

	typ := reflect.TypeFor[T]()
	if err := validateType(typ); err != nil {
		panic(eris.Wrapf(err, "failed to register event %T", *new(T)))
	}

	if meta, exists := w.eventTypes[typ]; exists {
		return Event[T]{
			world:       w,
			name:        meta.name,
			typ:         typ,
			attrs:       meta.attrs,
			dynamicName: meta.dynamicName,
		}
	}

	if name != "" {
		if prev, exists := w.eventNames[name]; exists && prev != typ {
			panic(eris.Errorf("event %s already registered with a different type: %v, not %v", name, prev, typ))
		}
	}

	registerCodec[T]()

	var zero T
	if err := w.debug.register(introspectEvent, name, zero); err != nil {
		panic(eris.Wrapf(err, "failed to register event to debug module %s", name))
	}

	if w.eventTypes == nil {
		w.eventTypes = make(map[reflect.Type]registeredEventMeta)
	}

	if w.eventNames == nil {
		w.eventNames = make(map[string]reflect.Type)
	}

	_, isNamed := any(zero).(Named)
	meta := registeredEventMeta{
		name:        name,
		attrs:       addOptions(attrEventType.String(fmt.Sprintf("%T", zero))),
		dynamicName: isNamed,
	}
	w.eventTypes[typ] = meta

	if name != "" {
		w.eventNames[name] = typ
	}

	return Event[T]{
		world:       w,
		name:        meta.name,
		typ:         typ,
		attrs:       meta.attrs,
		dynamicName: meta.dynamicName,
	}
}

// Event returns the typed handle for an already-registered event type T. It panics if T was not
// registered with RegisterEvent. Prefer capturing the handle returned by RegisterEvent at wiring
// time rather than calling Event on hot paths.
func (w *World) Event[T any]() Event[T] {
	typ := reflect.TypeFor[T]()

	meta, ok := w.eventTypes[typ]
	if !ok {
		panic(eris.Errorf("event %T is not registered; call RegisterEvent before StartGame", *new(T)))
	}

	return Event[T]{
		world:       w,
		name:        meta.name,
		typ:         typ,
		attrs:       meta.attrs,
		dynamicName: meta.dynamicName,
	}
}
