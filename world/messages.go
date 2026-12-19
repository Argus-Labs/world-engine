package world

import (
	"iter"
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/world/msgpack"
)

// ReplyCode classifies the outcome of a player command.
type ReplyCode uint8

const (
	// ReplyOK reports that the command succeeded.
	ReplyOK ReplyCode = 0
	// ReplyRejected reports a game-level rejection via [Cmd.Reject].
	ReplyRejected ReplyCode = 1
	// ReplyBadRequest reports a malformed or unknown command payload.
	ReplyBadRequest ReplyCode = 2
	// ReplyUnhandled reports a command type that Update never iterated with Command.All.
	ReplyUnhandled ReplyCode = 3
	// ReplyInternal reports a redacted internal failure via [Cmd.Fail].
	ReplyInternal ReplyCode = 4
)

// Reply is the per-command outcome returned in [TickResult.Replies].
type Reply struct {
	Sender  Identity
	ConnID  uint64
	Seq     uint64
	Code    ReplyCode
	Message string
	Err     error
}

// OK reports whether the command succeeded.
func (r Reply) OK() bool { return r.Code == ReplyOK }

// InputItem is one inbound command or host input handed to [World.Tick].
type InputItem struct {
	// Sender is the authenticated player identity for player commands, or HostIdentity for host inputs.
	Sender Identity
	// ConnID identifies the specific connection that sent this command (0 for non-session callers).
	ConnID uint64
	// Seq is the per-connection sequence number for player commands (0 for host inputs).
	Seq uint64
	// TypeID is the wire TypeID (optional when Body is supplied directly in tests/HostLink).
	TypeID uint32
	// Body holds the decoded Go value (value or pointer) of the command or input type.
	Body any
	// Host marks an unconditional host/platform input (exempt from player auth & UNHANDLED).
	Host bool
}

// EmittedEvent is one event emitted during a tick, encoded immediately at the call site.
type EmittedEvent struct {
	OrderIdx uint32
	TypeID   uint32
	Name     string
	// Target is empty for Broadcast events, or the recipient player Identity for To events.
	Target  Identity
	Payload []byte
}

// Cmd is one player command yielded by [Command.All]. The first rejection or failure verdict is
// final; later Reject/Fail calls on the same Cmd (or after the tick completes) are ignored.
type Cmd[T any] struct {
	Sender Identity
	Seq    uint64
	Body   T

	w     *World
	tick  TickNum
	reply *Reply
}

func (c Cmd[T]) canVerdict() bool {
	return c.reply != nil && c.w != nil && c.w.writable && c.w.tick == c.tick && c.reply.Code == ReplyOK
}

// Reject rejects the command with a player-visible message. Only the first verdict takes effect.
func (c Cmd[T]) Reject(msg string) {
	if !c.canVerdict() {
		return
	}

	c.reply.Code = ReplyRejected
	c.reply.Message = msg
}

// Fail rejects the command with a redacted internal error (logged on the server; never leaked raw).
func (c Cmd[T]) Fail(err error) {
	if err == nil || !c.canVerdict() {
		return
	}

	c.reply.Code = ReplyInternal
	c.reply.Message = "internal error"
	c.reply.Err = err
}

// Command is a handle to a registered player command type.
type Command[T any] struct {
	q *cmdQueue[T]
}

// NewCommand registers a player command type under explicit wireName.
func NewCommand[T any](reg *Registry, wireName string) Command[T] {
	vt := reflect.TypeFor[T]()
	reg.checkCommandType(wireName, vt)
	vc, tid := reg.registerType(wireName, msgpack.KindCommand, vt)

	q := &cmdQueue[T]{
		name:   wireName,
		typeID: tid,
		coder:  vc,
		typ:    vt,
	}
	reg.w.cmdByID[tid] = q
	reg.w.cmdByName[wireName] = q
	reg.w.cmdByType[vt] = q
	reg.w.cmds = append(reg.w.cmds, q)

	return Command[T]{q: q}
}

// TypeID returns the wire TypeID of this command.
func (c Command[T]) TypeID() uint32 { return c.q.typeID }

// All iterates over all commands of type T admitted for the current tick and marks each yielded
// command as handled so unrejected yielded commands receive [ReplyOK]. Commands already rejected
// (for example, by a [Registry.OnCommand] gate) are skipped. Commands skipped via early break
// remain unhandled and receive [ReplyUnhandled].
func (c Command[T]) All(ctx *Context) iter.Seq[Cmd[T]] {
	_ = ctx
	q := c.q

	return func(yield func(Cmd[T]) bool) {
		for i := range q.items {
			if q.items[i].reply != nil && q.items[i].reply.Code != ReplyOK {
				continue
			}

			q.visited[i] = true
			if !yield(q.items[i]) {
				return
			}
		}
	}
}

func (Command[T]) registerStructField(reg *Registry, tagName string) any {
	wireName := tagName
	if wireName == "" {
		wireName = reflect.TypeFor[T]().Name()
	}

	return NewCommand[T](reg, wireName)
}

type cmdQueueInternal interface {
	Name() string
	TypeID() uint32
	Coder() *msgpack.Coder
	enqueue(item InputItem, reply *Reply, w *World, tick TickNum, captureBody bool) (any, bool)
	finalizeUnhandled()
	clear()
}

type cmdQueue[T any] struct {
	name    string
	typeID  uint32
	coder   *msgpack.Coder
	typ     reflect.Type
	items   []Cmd[T]
	visited []bool
}

func (q *cmdQueue[T]) Name() string          { return q.name }
func (q *cmdQueue[T]) TypeID() uint32        { return q.typeID }
func (q *cmdQueue[T]) Coder() *msgpack.Coder { return q.coder }

func (q *cmdQueue[T]) enqueue(
	item InputItem, reply *Reply, w *World, tick TickNum, captureBody bool,
) (any, bool) {
	var (
		body  T
		boxed any
	)

	switch v := item.Body.(type) {
	case *T:
		if v == nil {
			return nil, false
		}

		body = *v

		if captureBody {
			boxed = body
		}
	case T:
		body = v

		if captureBody {
			boxed = item.Body
		}
	default:
		return nil, false
	}

	q.items = append(q.items, Cmd[T]{
		Sender: item.Sender,
		Seq:    item.Seq,
		Body:   body,
		w:      w,
		tick:   tick,
		reply:  reply,
	})
	q.visited = append(q.visited, false)

	return boxed, true
}

func (q *cmdQueue[T]) finalizeUnhandled() {
	for i := range q.items {
		if !q.visited[i] && q.items[i].reply.Code == ReplyOK {
			q.items[i].reply.Code = ReplyUnhandled
			q.items[i].reply.Message = "command unhandled"
		}
	}
}

func (q *cmdQueue[T]) clear() {
	clear(q.items)
	q.items = q.items[:0]
	clear(q.visited)
	q.visited = q.visited[:0]
}

// Input is a handle to a registered host/platform input type. Host inputs are exempt from player
// auth and UNHANDLED replies, and every input admitted via HostLink.Admit is unconditionally
// delivered to that tick.
type Input[T any] struct {
	q *inputQueue[T]
}

// NewInput registers a host/platform input type under wireName. Host inputs do not enter client
// schemas or client schema hashes, and may hold any Go type (including types with unexported fields).
func NewInput[T any](reg *Registry, wireName string) Input[T] {
	vt := reflect.TypeFor[T]()
	reg.checkInputRegistration(wireName, vt)
	tid := msgpack.TypeID(wireName)

	q := &inputQueue[T]{
		name:   wireName,
		typeID: tid,
		typ:    vt,
	}
	reg.w.inputByID[tid] = q
	reg.w.inputByType[vt] = q
	reg.w.inputs = append(reg.w.inputs, q)

	return Input[T]{q: q}
}

// All iterates over all host inputs of type T admitted for the current tick.
func (in Input[T]) All(ctx *Context) iter.Seq[T] {
	_ = ctx
	q := in.q

	return func(yield func(T) bool) {
		for i := range q.items {
			if !yield(q.items[i]) {
				return
			}
		}
	}
}

func (Input[T]) registerStructField(reg *Registry, tagName string) any {
	wireName := tagName
	if wireName == "" {
		if name := reflect.TypeFor[T]().Name(); name != "" {
			wireName = "host." + name
		}
	}

	return NewInput[T](reg, wireName)
}

type inputQueueInternal interface {
	enqueue(body any) bool
	clear()
}

type inputQueue[T any] struct {
	name   string
	typeID uint32
	typ    reflect.Type
	items  []T
}

func (q *inputQueue[T]) enqueue(body any) bool {
	switch v := body.(type) {
	case *T:
		if v == nil {
			return false
		}

		q.items = append(q.items, *v)

		return true
	case T:
		q.items = append(q.items, v)
		return true
	default:
		return false
	}
}

func (q *inputQueue[T]) clear() {
	clear(q.items)
	q.items = q.items[:0]
}

// Event is a handle to a registered server event type. Events are encoded immediately at Broadcast
// or To and stamped with a monotonically increasing per-tick OrderIdx so clients reconstruct exact
// emission order across Broadcast and To calls.
type Event[T any] struct {
	w      *World
	name   string
	typeID uint32
	coder  *msgpack.Coder
}

// NewEvent registers an outbound event type under explicit wireName.
func NewEvent[T any](reg *Registry, wireName string) Event[T] {
	vt := reflect.TypeFor[T]()
	vc, tid := reg.registerType(wireName, msgpack.KindEvent, vt)

	ev := Event[T]{
		w:      reg.w,
		name:   wireName,
		typeID: tid,
		coder:  vc,
	}

	if vc != nil {
		reg.w.registerEventEntry(vt, func(w *World, target Identity, payload any, broadcast bool) {
			emitAnyEvent[T](w, wireName, tid, vc, target, payload, broadcast)
		})
	}

	return ev
}

func emitAnyEvent[T any](
	w *World,
	name string,
	typeID uint32,
	coder *msgpack.Coder,
	target Identity,
	payload any,
	broadcast bool,
) {
	var ptr unsafe.Pointer

	switch v := payload.(type) {
	case *T:
		if v == nil {
			return
		}

		ptr = unsafe.Pointer(v)
	case T:
		ptr = unsafe.Pointer(&v)
	default:
		return
	}

	if broadcast {
		w.emitBroadcastPtr(name, typeID, coder, ptr)
		return
	}

	w.emitToPtr(name, typeID, coder, target, ptr)
}

// TypeID returns the wire TypeID of this event.
func (e Event[T]) TypeID() uint32 { return e.typeID }

// Broadcast emits v to all connected sessions (or to each unique non-empty identity returned by
// [Registry.SetBroadcastTargets] when configured) in exact per-tick emission order.
func (e Event[T]) Broadcast(ctx *Context, v T) {
	_ = ctx

	e.w.emitBroadcastPtr(e.name, e.typeID, e.coder, unsafe.Pointer(&v))
}

// To emits v only to sessions of target in exact per-tick emission order.
func (e Event[T]) To(ctx *Context, target Identity, v T) {
	_ = ctx

	e.w.emitToPtr(e.name, e.typeID, e.coder, target, unsafe.Pointer(&v))
}

func (Event[T]) registerStructField(reg *Registry, tagName string) any {
	wireName := tagName
	if wireName == "" {
		wireName = reflect.TypeFor[T]().Name()
	}

	return NewEvent[T](reg, wireName)
}
