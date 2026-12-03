package cardinal

import (
	"context"
	"iter"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/micro"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rotisserie/eris"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// Command is a typed, world-bound handle to one registered command queue.
// Obtain a handle from World.RegisterCommand or World.Command.
type Command[T any] struct {
	q *typedCommandQueue[T]
}

// Name returns the command's registered wire name.
func (c Command[T]) Name() string {
	if c.q == nil {
		panicZeroHandle[T]("Command")
	}

	return c.q.name
}

// Len returns the number of commands of type T drained for the current tick.
func (c Command[T]) Len() int {
	if c.q == nil {
		panicZeroHandle[T]("Command")
	}

	return len(c.q.drained)
}

// All yields every command of type T received for the current tick in arrival order. Order holds
// within one type only: systems see each type's commands together, not interleaved with other
// types by arrival. A command sent after another command's send returned is never seen in an
// earlier tick than it.
func (c Command[T]) All() iter.Seq[CommandContext[T]] {
	return func(yield func(CommandContext[T]) bool) {
		if c.q == nil {
			panicZeroHandle[T]("Command")
		}

		for i := range c.q.drained {
			cmd := &c.q.drained[i]

			payload := cmd.payload.(T) //nolint:errcheck // This queue decoded every payload as T.
			if !yield(CommandContext[T]{Payload: payload, sender: cmd.sender}) {
				return
			}
		}
	}
}

func (c Command[T]) bindFromWorld(w *World, tag string) any {
	rejectHandleTag(tag)

	if c.q != nil {
		// The queue does not record its world, so compare it with w's queue for T.
		name, err := typeName[T]()
		q, lookupErr := w.commands.lookupTyped[T](name)
		requireSameWorld(err == nil && lookupErr == nil && q == c.q)

		return nil
	}

	return w.Command[T]()
}

// CommandContext holds a command's decoded payload along with who sent it.
type CommandContext[T any] struct {
	Payload T
	sender  commandSender
}

// Sender returns who sent the command for display: the player ID, or the sending shard's address
// as "project.shard". Use Player or Shard to act on the sender.
func (c CommandContext[T]) Sender() string { return c.sender.id }

// Player returns the player ID and true when a client sent the command.
func (c CommandContext[T]) Player() (PlayerID, bool) { return c.sender.player() }

// PlayerID returns the sending player's ID. It panics if the command was sent by another shard
// rather than a player; use on commands registered with FromPlayers or check Player first.
func (c CommandContext[T]) PlayerID() PlayerID {
	id, ok := c.sender.player()
	if !ok {
		panic(eris.Errorf("cardinal: command was sent by shard %q, not a player", c.sender.id))
	}

	return id
}

// Shard returns the sending shard and true when another shard sent the command.
func (c CommandContext[T]) Shard() (OtherWorld, bool) { return c.sender.otherWorld() }

// -------------------------------------------------------------------------------------------------
// Command sender policies
// -------------------------------------------------------------------------------------------------

// Senders declares who may send a command. Pass it to World.RegisterCommand. A command registered
// without one accepts both players and shards.
type Senders uint8

const (
	// FromPlayers restricts a command to authenticated player clients.
	FromPlayers Senders = 1 << iota
	// FromShards restricts a command to other shards via SendToShard or RemoteCommand.
	FromShards
)

// Reason describes why Cardinal rejected a command before any system saw it.
type Reason string

const (
	// PlayerOnly means a shard sent a command registered with FromPlayers.
	PlayerOnly Reason = "player_only"
	// ShardOnly means a player sent a command registered with FromShards.
	ShardOnly Reason = "shard_only"
)

// CommandRejected is the event Cardinal sends to a player whose command it rejected due to a
// sender policy. Game-rule rejections (such as cooldowns) remain game events.
type CommandRejected struct {
	Command   string
	Reason    Reason
	CommandID uint64 // The rejected command's Idempotent.CommandID; 0 if it had none
}

// Name returns the wire event name for CommandRejected.
func (CommandRejected) Name() string { return "command_rejected" }

// -------------------------------------------------------------------------------------------------
// Internal command queue and manager
// -------------------------------------------------------------------------------------------------

type commandRecord struct {
	name    string
	address *micro.ServiceAddress
	sender  commandSender
	payload any
	span    oteltrace.SpanContext
	reply   *replyWaiter // The SendCommandWithReply request awaiting this command's reply, if any
}

type commandSender struct {
	id    string // Player ID, or the sending shard's address as "project.shard"
	shard bool   // Whether id is a shard's address
}

func playerSender(id PlayerID) commandSender {
	assert.That(id != "", "player sender has empty ID")
	return commandSender{id: id}
}

func shardSender(address *micro.ServiceAddress) commandSender {
	assert.That(address != nil, "shard sender has nil address")
	return commandSender{id: micro.String(address), shard: true}
}

func (s commandSender) player() (PlayerID, bool) {
	if s.shard {
		return "", false
	}

	return s.id, s.id != ""
}

// otherWorld splits a shard sender's address at its one dot: neither part may contain one, which
// micro validates on every inbound inter-shard command.
func (s commandSender) otherWorld() (OtherWorld, bool) {
	if !s.shard {
		return OtherWorld{}, false
	}

	project, shardID, _ := strings.Cut(s.id, ".")

	return OtherWorld{Project: project, ShardID: shardID}, true
}

type commandID = uint32

const (
	maxCommandID                 = math.MaxUint32 - 1
	initialCommandBufferCapacity = 128
	initialCommandQueueCapacity  = 1024
)

// commandQueue decodes and queues one command type. The tick goroutine drains it once per tick
// into the records systems read.
type commandQueue interface {
	enqueue(context.Context, *iscv1.Command, commandSender) error
	buffer() *commandBuffer
	len() int
	zero() any
}

// commandBuffer holds one command type's queued records and the records drained for the current
// tick. enqueue may run on any goroutine; drained is read and written only on the tick goroutine.
type commandBuffer struct {
	mu      sync.Mutex
	pending []commandRecord // Guarded by mu
	drained []commandRecord
}

func (b *commandBuffer) buffer() *commandBuffer { return b }

func (b *commandBuffer) len() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return len(b.pending)
}

// drain makes the queued records the current tick's, retiring the previous tick's. The retired
// buffer is cleared before it is reused for queueing, so it keeps no payload reachable.
func (b *commandBuffer) drain() {
	clear(b.drained)

	b.mu.Lock()
	b.pending, b.drained = b.drained[:0], b.pending
	b.mu.Unlock()
}

// reset drops both the queued and the current tick's records.
func (b *commandBuffer) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()

	clear(b.pending)
	b.pending = b.pending[:0]
	clear(b.drained)
	b.drained = b.drained[:0]
}

type typedCommandQueue[T any] struct {
	commandBuffer

	name string
}

func newTypedCommandQueue[T any](name string) *typedCommandQueue[T] {
	registerCodec[T]()

	return &typedCommandQueue[T]{
		name:    name,
		pending: make([]commandRecord, 0, initialCommandQueueCapacity),
		drained: make([]commandRecord, 0, initialCommandBufferCapacity),
	}
}

func newCommandQueue[T any]() commandQueue {
	name, err := typeName[T]()
	if err != nil {
		panic(err)
	}

	return newTypedCommandQueue[T](name)
}

func (q *typedCommandQueue[T]) enqueue(ctx context.Context, cmd *iscv1.Command, sender commandSender) error {
	if cmd.GetName() != q.name {
		return eris.Errorf("mismatched command name, expected %s, actual %s", q.name, cmd.GetName())
	}

	var payload T
	if err := deserializeValue(cmd.GetPayload(), &payload); err != nil {
		return eris.Wrapf(err, "failed to decode command payload for %q", q.name)
	}

	q.mu.Lock()
	q.pending = append(q.pending, commandRecord{
		name:    cmd.GetName(),
		address: cmd.GetAddress(),
		sender:  sender,
		payload: payload,
		span:    oteltrace.SpanContextFromContext(ctx),
		reply:   replyWaiterFrom(ctx),
	})
	q.mu.Unlock()

	return nil
}

func (q *typedCommandQueue[T]) zero() any {
	var zero T
	return zero
}

// errCommandsClosed reports a command sent after the shard stopped taking commands to shut down.
var errCommandsClosed = eris.New("the shard is shutting down and takes no more commands")

// commandManager holds every command queue. Registration happens before start; after that, enqueue
// may run on any goroutine while drain and clear run on the tick goroutine.
type commandManager struct {
	// cut makes each drain one cut across all queues: enqueue holds it shared and drain exclusively,
	// so a command enqueued after another returned is never drained in an earlier tick.
	cut     sync.RWMutex
	closed  bool // Guarded by cut. Set once the shard stops taking commands; enqueue then fails.
	nextID  commandID
	catalog map[string]commandID
	types   []reflect.Type
	queues  []commandQueue
}

func newCommandManager() commandManager {
	return commandManager{
		catalog: make(map[string]commandID),
		types:   make([]reflect.Type, 0),
		queues:  make([]commandQueue, 0),
	}
}

func (m *commandManager) register(name string, queue commandQueue) (commandID, error) {
	if name == "" {
		return 0, eris.New("command name cannot be empty")
	}

	typ := reflect.TypeOf(queue.zero())
	if id, exists := m.catalog[name]; exists {
		if m.types[id] != typ {
			return 0, eris.Errorf(
				"command %s already registered with a different type: %v, not %v", name, m.types[id], typ)
		}

		return id, nil
	}

	if m.nextID > maxCommandID {
		return 0, eris.New("max number of commands exceeded")
	}

	id := m.nextID
	m.catalog[name] = id
	m.types = append(m.types, typ)
	m.queues = append(m.queues, queue)
	m.nextID++
	assert.That(int(m.nextID) == len(m.queues), "command id doesn't match number of commands")

	return id, nil
}

func (m *commandManager) enqueue(ctx context.Context, cmd *iscv1.Command, sender commandSender) error {
	assert.That(cmd.GetName() != "", "command has empty name")
	assert.That(cmd.GetAddress() != nil, "command has nil address")
	assert.That(sender.id != "", "command has no sender")

	name := cmd.GetName()

	id, exists := m.catalog[name]
	if !exists {
		return eris.Errorf("unregistered command: %s", name)
	}

	m.cut.RLock()
	defer m.cut.RUnlock()

	if m.closed {
		return errCommandsClosed
	}

	return m.queues[id].enqueue(ctx, cmd, sender)
}

// setClosed stops (true) or resumes (false) taking commands. Once it stops, every command an
// enqueue accepted is already queued for the next drain.
func (m *commandManager) setClosed(closed bool) {
	m.cut.Lock()
	defer m.cut.Unlock()

	m.closed = closed
}

// pending returns how many commands are queued for the next drain.
func (m *commandManager) pending() int {
	n := 0
	for _, q := range m.queues {
		n += q.len()
	}

	return n
}

func (m *commandManager) registerTyped[T any](name string) (*typedCommandQueue[T], commandID, error) {
	q := newTypedCommandQueue[T](name)

	id, err := m.register(name, q)
	if err != nil {
		return nil, 0, err
	}

	existing, ok := m.queues[id].(*typedCommandQueue[T])
	assert.That(ok, "registered command queue type mismatch")

	return existing, id, nil
}

func (m *commandManager) lookupTyped[T any](name string) (*typedCommandQueue[T], error) {
	id, exists := m.catalog[name]
	if !exists {
		return nil, eris.Errorf("command %s is not registered; call RegisterCommand before StartGame", name)
	}

	q, ok := m.queues[id].(*typedCommandQueue[T])
	if !ok {
		return nil, eris.Errorf("command %s is registered as %v, not %T", name, m.types[id], *new(T))
	}

	return q, nil
}

func (m *commandManager) get(id commandID) ([]commandRecord, error) {
	if id >= m.nextID {
		return nil, eris.Errorf("unregistered command id: %d", id)
	}

	return m.queues[id].buffer().drained, nil
}

// drain makes every queued command the current tick's and returns them all, grouped by type.
func (m *commandManager) drain() []commandRecord {
	n := 0

	m.cut.Lock()
	for _, q := range m.queues {
		q.buffer().drain()
		n += len(q.buffer().drained)
	}
	m.cut.Unlock()

	all := make([]commandRecord, 0, n)
	for _, q := range m.queues {
		all = append(all, q.buffer().drained...)
	}

	return all
}

// retain removes the current tick's commands that keep rejects. It calls keep once per command, in
// drain order.
func (m *commandManager) retain(keep func(commandRecord) bool) {
	for _, q := range m.queues {
		b := q.buffer()
		b.drained = slices.DeleteFunc(b.drained, func(rec commandRecord) bool { return !keep(rec) })
	}
}

func (m *commandManager) clear() {
	m.cut.Lock()
	defer m.cut.Unlock()

	for _, q := range m.queues {
		q.buffer().reset()
	}
}

func (m *commandManager) names() []string {
	return slices.Sorted(maps.Keys(m.catalog))
}

func (m *commandManager) zero(name string) any {
	id, exists := m.catalog[name]
	assert.That(exists, "command doesn't exist")

	return m.queues[id].zero()
}

// -------------------------------------------------------------------------------------------------
// Registration
// -------------------------------------------------------------------------------------------------

// RegisterCommand registers a command type before world startup and returns its typed Command[T]
// handle. Registering the same type again returns the same handle.
//
// Pass FromPlayers or FromShards in senders to restrict who may send the command; when omitted (or
// combined as FromPlayers|FromShards), both players and shards are accepted. When a sender policy
// rejects a player command, Cardinal sends a CommandRejected event to that player before systems
// run; rejected shard commands are logged and dropped. Embed Idempotent by value in T to make a
// player's retries of the same command safe.
//
// Implementing Named is optional; when omitted, T's bare Go type name is used on the wire (so
// renaming the Go type renames the wire command unless Named is implemented). Registration panics
// if T contains unserializable fields (chan, func, [unsafe.Pointer], interfaces, invalid map keys,
// recursive mutable cycles, or broken custom codecs).
func (w *World) RegisterCommand[T any](senders ...Senders) Command[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register command %T", *new(T)))
	}

	if err := validateType(reflect.TypeFor[T]()); err != nil {
		panic(eris.Wrapf(err, "failed to register command %s", name))
	}

	var allowed Senders
	for _, s := range senders {
		allowed |= s
	}

	if allowed != 0 {
		if w.commandSenders == nil {
			w.commandSenders = make(map[string]Senders)
		}

		if prev, declared := w.commandSenders[name]; declared && prev != allowed {
			panic(eris.Errorf(
				"command %s already registered with a different Senders policy (%d, not %d)", name, prev, allowed,
			))
		}

		w.commandSenders[name] = allowed
		if w.rejectEvent.world == nil {
			w.rejectEvent = w.RegisterEvent[CommandRejected]()
		}
	}

	if _, ok := any(*new(T)).(idempotentCommand); ok {
		if err := checkIdempotentByValue(reflect.TypeFor[T]()); err != nil {
			panic(eris.Wrapf(err, "failed to register command %s", name))
		}

		if w.idempotentCommands == nil {
			w.idempotentCommands = make(map[string]struct{})
		}

		w.idempotentCommands[name] = struct{}{}
	}

	q, _, err := w.commands.registerTyped[T](name)
	if err != nil {
		panic(eris.Wrapf(err, "failed to register command %s", name))
	}

	var zero T
	if err := w.debug.register(introspectCommand, name, zero); err != nil {
		panic(eris.Wrapf(err, "failed to register command to debug module %s", name))
	}

	w.service.registerCommandHandler(name)
	w.metrics.registerCommand(name)

	return Command[T]{q: q}
}

// admitCommands enforces command sender policies and command IDs before any system reads the
// tick's commands. It removes every command that is not admitted, tells each rejected player why,
// fails the reply waiter of each removed command, and arms the reply waiter of each admitted one.
func (w *World) admitCommands() {
	w.judged.forget(w.Timestamp())

	if len(w.commandSenders) != 0 || len(w.idempotentCommands) != 0 {
		w.judgeCommands()
	}

	var armed []*replyWaiter

	for _, q := range w.commands.queues {
		for _, rec := range q.buffer().drained {
			if rec.reply != nil {
				armed = append(armed, rec.reply)
			}
		}
	}

	if len(armed) != 0 {
		w.service.armReplyWaiters(armed)
	}
}

// judgeCommands removes every drained command that its sender policy or command ID does not admit.
func (w *World) judgeCommands() {
	type rejection struct {
		cmd    commandRecord
		reason Reason
		id     uint64
	}

	var rejected []rejection

	w.commands.retain(func(cmd commandRecord) bool {
		var id uint64

		if len(w.idempotentCommands) != 0 {
			if c, ok := cmd.payload.(idempotentCommand); ok {
				id = c.idempotentID()
			}
		}

		var reason Reason

		keep := true
		if player, isPlayer := cmd.sender.player(); isPlayer && id != 0 {
			keep, reason = w.admitRemembered(cmd.name, player, id)
		} else if reason = w.judgeSender(cmd.name, cmd.sender); reason != "" {
			keep = false
		}

		if !keep {
			if cmd.reply != nil {
				cmd.reply.refuse(cmd.name, id, reason)
			}

			if reason != "" {
				rejected = append(rejected, rejection{cmd: cmd, reason: reason, id: id})
			}
		}

		return keep
	})

	for _, r := range rejected {
		if player, ok := r.cmd.sender.player(); ok {
			w.rejectEvent.SendTo(player, CommandRejected{Command: r.cmd.name, Reason: r.reason, CommandID: r.id})
			continue
		}

		w.tel.Logger.Warn().Str("command", r.cmd.name).Str("sender", r.cmd.sender.id).
			Str("reason", string(r.reason)).Msg("rejected a command from another shard")
	}
}

// admitRemembered judges a player's command that carries a nonzero ID. A remembered (command, ID) gets its
// first verdict again without being judged: a repeat of an admitted command is dropped with no
// reason. A new ID is judged and its verdict remembered.
func (w *World) admitRemembered(name string, player PlayerID, id uint64) (bool, Reason) {
	if reason, remembered := w.judged.recall(player, name, id); remembered {
		return false, reason
	}

	reason := w.judgeSender(name, playerSender(player))
	if w.judged == nil {
		w.judged = commandMemory{}
	}

	w.judged.remember(player, judgedCommand{command: name, id: id, at: w.Timestamp(), verdict: reason})

	return reason == "", reason
}

// judgeSender returns why the command's sender policy rejects sender, or "" if it admits it.
func (w *World) judgeSender(name string, sender commandSender) Reason {
	policy := w.commandSenders[name]
	if policy == 0 || policy == (FromPlayers|FromShards) {
		return ""
	}

	_, isPlayer := sender.player()

	switch policy {
	case FromPlayers:
		if !isPlayer {
			return PlayerOnly
		}
	case FromShards:
		if isPlayer {
			return ShardOnly
		}
	}

	return ""
}

// Command returns the typed handle for an already-registered command type T. It panics if T was
// not registered with RegisterCommand. Prefer capturing the handle returned by RegisterCommand at
// wiring time rather than calling Command on hot paths.
func (w *World) Command[T any]() Command[T] {
	name, err := typeName[T]()
	if err != nil {
		panic(err)
	}

	q, err := w.commands.lookupTyped[T](name)
	if err != nil {
		panic(err)
	}

	return Command[T]{q: q}
}
