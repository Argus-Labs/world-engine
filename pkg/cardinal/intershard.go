package cardinal

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/argus-labs/world-engine/pkg/telemetry/trace"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
	otelcodes "go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RemoteCommand is a typed, world-bound handle for sending command type T to another shard.
// Obtain one from World.RegisterRemoteCommand or World.RemoteCommand, or declare a
// RemoteCommand[T] field on a System struct to have it auto-wired at RegisterSystem.
//
// Validation and wire-name resolution happen once at registration time instead of on every send.
type RemoteCommand[T any] struct {
	world   *World
	to      OtherWorld
	address *micro.ServiceAddress
	name    string
	typ     reflect.Type
}

type remoteCommandMeta struct {
	to        OtherWorld
	address   *micro.ServiceAddress
	name      string
	ambiguous bool
}

// Name returns the command's registered wire name.
func (r RemoteCommand[T]) Name() string {
	if r.world == nil {
		panicZeroHandle[T]("RemoteCommand")
	}

	return r.name
}

// To returns the target shard address bound to this handle.
func (r RemoteCommand[T]) To() OtherWorld {
	if r.world == nil {
		panicZeroHandle[T]("RemoteCommand")
	}

	return r.to
}

// Send encodes cmd with MessagePack and enqueues it for delivery to the target shard at end of
// tick. Subsequent mutations to slices or maps in cmd cannot affect the wire payload.
func (r RemoteCommand[T]) Send(cmd T) {
	if r.world == nil {
		panicZeroHandle[T]("RemoteCommand")
	}

	data, err := serializeValue(cmd)
	if err != nil {
		panic(fmt.Sprintf("encode %s: %v", r.name, err))
	}

	r.world.events.enqueue(eventRecord{
		kind: eventKindInterShardCommand,
		payload: encodedEventPayload{
			name:    r.name,
			data:    data,
			typ:     r.typ,
			address: r.address,
		},
	})
}

func (r RemoteCommand[T]) bindFromWorld(w *World, tag string) any {
	rejectHandleTag(tag)

	if r.world != nil {
		requireSameWorld(r.world == w)

		return nil
	}

	return w.RemoteCommand[T]()
}

const interShardSendTimeout = 10 * time.Second

// interShard receives commands from other shards and sends this shard's commands to them, without the
// tick ever waiting on NATS. Receiving mirrors sending: handlers queue incoming commands for the tick to
// drain at its start, and the tick queues outgoing commands for the senders, draining at its end.
//
// Each target with unsent commands has one sender goroutine, which sends them one at a time and waits
// for each ack before the next. A target that cannot ack one command gets no more until it does or the
// send times out, nothing counts as sent without an ack, and order to that target holds. Targets do not
// wait on each other, so probing many shards takes at most one send timeout however many of them hang.
// A sender removes its target's entry and exits when its queue is empty, so idle targets cost nothing;
// a hung target's backlog grows in memory until it drains, by design.
//
// enqueue, drain and stop must be called from the tick goroutine, which owns queued.
type interShard struct {
	address *micro.ServiceAddress
	client  *micro.Client
	inbox   *commandManager // Shared with client commands
	log     zerolog.Logger
	queued  []queuedCommand

	mu      sync.Mutex              // Guards senders and every targetQueue; never held during a send
	senders map[string]*targetQueue // Exactly the targets whose sender is running
	running sync.WaitGroup          // Running senders, for stop
}

// targetQueue holds one target's drained batches, oldest first.
type targetQueue struct {
	pending [][]queuedCommand
}

// queuedCommand keeps the enqueuing span as parent, so the send joins the tick's trace after the tick ends.
type queuedCommand struct {
	parent  oteltrace.SpanContext
	to      *micro.ServiceAddress
	name    string
	payload []byte
}

func newInterShard(
	address *micro.ServiceAddress, client *micro.Client, inbox *commandManager, log zerolog.Logger,
) *interShard {
	return &interShard{
		address: address,
		client:  client,
		inbox:   inbox,
		log:     log,
		senders: make(map[string]*targetQueue),
	}
}

func (s *interShard) start(svc *micro.Service, commands map[string]struct{}) error {
	for name := range commands {
		if err := svc.AddCommand(name, s.handle); err != nil {
			return eris.Wrapf(err, "failed to register %s command handler", name)
		}
	}

	return nil
}

// handle receives one command from another shard. The ack it returns means the command was queued,
// not that a tick has processed it; a queued command runs before the shard stops, unless it
// crashes. A shard that is shutting down acknowledges nothing.
func (s *interShard) handle(ctx context.Context, cmd micro.Command) error {
	if err := ctx.Err(); err != nil {
		return status.Error(codes.Canceled, eris.Wrap(err, "context cancelled").Error())
	}

	oteltrace.SpanFromContext(ctx).SetAttributes(attrCommandName.String(cmd.Name))

	received := &iscv1.Command{Name: cmd.Name, Address: s.address, Payload: cmd.Payload}
	if err := s.inbox.enqueue(ctx, received, shardSender(cmd.From)); err != nil {
		if eris.Is(err, errCommandsClosed) {
			return status.Error(codes.Unavailable, err.Error())
		}

		return status.Error(codes.InvalidArgument, eris.Wrap(err, "failed to enqueue command").Error())
	}

	return nil
}

func (s *interShard) enqueue(ctx context.Context, to *micro.ServiceAddress, name string, payload []byte) {
	s.queued = append(s.queued, queuedCommand{
		parent:  oteltrace.SpanContextFromContext(ctx),
		to:      to,
		name:    name,
		payload: payload,
	})
}

func (s *interShard) drain() {
	if len(s.queued) == 0 {
		return
	}

	batches := make(map[string][]queuedCommand)

	for _, c := range s.queued {
		target := micro.String(c.to)
		batches[target] = append(batches[target], c)
	}

	s.queued = nil

	s.mu.Lock()
	defer s.mu.Unlock()

	for target, batch := range batches {
		q, ok := s.senders[target]
		if !ok {
			q = &targetQueue{}
			s.senders[target] = q

			s.running.Add(1)
			go s.sendLoop(target, q)
		}

		q.pending = append(q.pending, batch)
	}
}

// sendLoop sends target's batches until its queue is empty, then removes the entry and exits. The check
// and the removal share drain's lock, so drain either appends to a queue this loop will still see or
// starts a new sender after this one has sent everything, which keeps order to the target.
func (s *interShard) sendLoop(target string, q *targetQueue) {
	defer s.running.Done()

	for {
		s.mu.Lock()
		if len(q.pending) == 0 {
			delete(s.senders, target)
			s.mu.Unlock()

			return
		}

		batch := q.pending[0]
		q.pending[0] = nil
		q.pending = q.pending[1:]
		s.mu.Unlock()

		for _, c := range batch {
			s.send(c)
		}
	}
}

func (s *interShard) send(c queuedCommand) {
	// The NATS client injects this span into the request headers, so the receiving shard's handler
	// span (and the tick that drains the command there) joins the sending tick's trace.
	ctx := oteltrace.ContextWithSpanContext(context.Background(), c.parent)

	ctx, span := trace.New(ctx, spanInterShardSend, oteltrace.WithAttributes(
		attrCommandName.String(c.name), attrCommandTarget.String(micro.String(c.to))))
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, interShardSendTimeout)
	defer cancel()

	if err := s.client.SendCommand(ctx, s.address, c.to, c.name, c.payload); err != nil {
		span.RecordError(err)
		span.SetStatus(otelcodes.Error, "send failed")
		s.log.Error().Err(err).Str("command", c.name).Msg("inter-shard command dropped: send failed")
	}
}

// stop waits until ctx for drained commands to be sent. Commands enqueued but not drained belong to a tick
// that did not finish and are dropped. Call it once, after the tick loop has stopped.
func (s *interShard) stop(ctx context.Context) {
	done := make(chan struct{})

	go func() {
		s.running.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		s.log.Error().Msg("inter-shard commands not sent before the shutdown deadline")
	}
}

// OtherWorld is a type that represents the address of an external service.
type OtherWorld struct {
	Project string
	ShardID string
}

// -------------------------------------------------------------------------------------------------
// Registration
// -------------------------------------------------------------------------------------------------

// RegisterRemoteCommand registers an outgoing inter-shard command type T addressed to shard to and
// returns its typed RemoteCommand[T] handle. Type validation and wire-name resolution happen once
// here instead of on every Send call. When T is registered for a single destination shard,
// RemoteCommand[T] fields on System structs are auto-wired at RegisterSystem.
func (w *World) RegisterRemoteCommand[T any](to OtherWorld) RemoteCommand[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	if to.ShardID == "" {
		panic(eris.Errorf("failed to register remote command %T: target ShardID cannot be empty", *new(T)))
	}

	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register remote command %T", *new(T)))
	}

	typ := reflect.TypeFor[T]()
	if err := validateType(typ); err != nil {
		panic(eris.Wrapf(err, "failed to register remote command %s", name))
	}

	registerCodec[T]()

	address := micro.GetAddress(to.Project, to.ShardID)

	if w.remoteCommands == nil {
		w.remoteCommands = make(map[reflect.Type]remoteCommandMeta)
	}

	if existing, exists := w.remoteCommands[typ]; exists {
		if existing.to != to {
			existing.ambiguous = true
			w.remoteCommands[typ] = existing
		}
	} else {
		w.remoteCommands[typ] = remoteCommandMeta{
			to:      to,
			address: address,
			name:    name,
		}
	}

	return RemoteCommand[T]{
		world:   w,
		to:      to,
		address: address,
		name:    name,
		typ:     typ,
	}
}

// RemoteCommand returns the typed handle for an outgoing inter-shard command type T registered
// with RegisterRemoteCommand. It panics if T was not registered or if T was registered for more
// than one destination shard (in which case pass the explicit handle returned by
// RegisterRemoteCommand).
func (w *World) RemoteCommand[T any]() RemoteCommand[T] {
	typ := reflect.TypeFor[T]()

	meta, ok := w.remoteCommands[typ]
	if !ok {
		panic(eris.Errorf("remote command %T is not registered; call RegisterRemoteCommand before StartGame", *new(T)))
	}

	if meta.ambiguous {
		panic(eris.Errorf(
			"remote command %T is registered for multiple destination shards; "+
				"pass the handle returned by RegisterRemoteCommand explicitly",
			*new(T),
		))
	}

	return RemoteCommand[T]{
		world:   w,
		to:      meta.to,
		address: meta.address,
		name:    meta.name,
		typ:     typ,
	}
}

// SendToShard sends cmd to another shard, addressed by to. cmd is eagerly encoded with MessagePack
// at this call site so subsequent mutations to slices or maps in cmd cannot affect the wire payload
// and unencodable payloads fail immediately.
func (w *World) SendToShard(to OtherWorld, cmd any) {
	name, err := valueName(cmd)
	if err != nil {
		panic(eris.Wrapf(err, "SendToShard: invalid command %T", cmd))
	}

	if to.ShardID == "" {
		w.Logger().Error().Str("command", name).Msg("SendToShard: empty target shard address, dropping command")
		return
	}

	data, err := serializeValue(cmd)
	if err != nil {
		panic(fmt.Sprintf("encode %s: %v", name, err))
	}

	serviceAddress := micro.GetAddress(to.Project, to.ShardID)
	w.events.enqueue(eventRecord{
		kind: eventKindInterShardCommand,
		payload: encodedEventPayload{
			name:    name,
			data:    data,
			typ:     reflect.TypeOf(cmd),
			address: serviceAddress,
		},
	})
}
