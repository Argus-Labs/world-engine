package cardinal

import (
	"errors"
	"fmt"
	"reflect"
)

// Cmd is one inbound command with its verified sender.
type Cmd[T any] struct {
	Sender Identity
	Body   T
}

// inputTarget is where Tick delivers an input: a command queue or an external signal.
type inputTarget interface {
	senders() Senders
	// admit queues body, which is a value of the target's type or a pointer to one and arrived as
	// input number reply. It copies what a pointer points at, and reports false for a nil pointer.
	admit(sender Identity, body any, reply int) bool
}

// anyCmdQueue is a command queue whose type the caller does not know.
type anyCmdQueue interface {
	inputTarget
	schema() *SchemaEntry
	hasHandler() bool
	// finish replies ErrUnhandled to every command its system did not reach, and empties the queue.
	finish(replies []Reply)
	reset()
}

type queuedCmd[T any] struct {
	cmd   Cmd[T]
	reply int
	done  bool
}

// cmdQueue holds one tick's commands of one type, in arrival order.
type cmdQueue[T any] struct {
	entry   *SchemaEntry
	items   []queuedCmd[T]
	handled bool
}

func (q *cmdQueue[T]) schema() *SchemaEntry { return q.entry }
func (q *cmdQueue[T]) senders() Senders     { return q.entry.From }
func (q *cmdQueue[T]) hasHandler() bool     { return q.handled }

func (q *cmdQueue[T]) admit(sender Identity, body any, reply int) bool {
	v, ok := inputBody[T](body)
	if ok {
		q.items = append(q.items, queuedCmd[T]{cmd: Cmd[T]{Sender: sender, Body: v}, reply: reply})
	}

	return ok
}

// inputBody copies an input body out of the interface it arrived in. The shard found the target
// by the body's type, so body is a T or a *T; it reports false for a nil *T.
func inputBody[T any](body any) (T, bool) {
	switch b := body.(type) {
	case *T:
		if b != nil {
			return *b, true
		}
	case T:
		return b, true
	}

	var zero T

	return zero, false
}

func (q *cmdQueue[T]) finish(replies []Reply) {
	for i := range q.items {
		if !q.items[i].done {
			refuse(&replies[q.items[i].reply], CodeUnhandled, "command was not handled", ErrUnhandled)
		}
	}

	q.reset()
}

func (q *cmdQueue[T]) reset() {
	clear(q.items)
	q.items = q.items[:0]
}

// Cmds is this tick's batch of one command type. Exactly one system holds Cmds[T] for each
// command type.
type Cmds[T any] struct {
	queue *cmdQueue[T]
	ctx   *systemCtx
}

// Each runs f once per command, in arrival order, each inside its own savepoint.
//
// If f returns an error, everything the system did during that call is undone: table and
// singleton writes, spawns and destroys, signals sent, events emitted and urgent marks. That
// includes writes made through a pointer the system took from Mut earlier, before Each or in an
// earlier command. A derived resource the call built is invalidated, since it was built from
// those writes. The error becomes the command's reply: an error from Reject is shown to the
// client, any other is reported to it as an internal error.
//
// Inside f, write a row with Get and Set, or with Update. A pointer taken from Mut is saved again by
// the savepoint of every later command, so a batch that takes Mut on a new row in each command
// costs the square of its length (see the package documentation, Writing rows).
//
// A command the system never passes to f is replied to with ErrUnhandled. Each panics if called
// from inside f or from inside an Update callback. A panic in f is not a rejection: it aborts the
// tick.
func (c Cmds[T]) Each(f func(Cmd[T]) error) {
	shard := c.ctx.shard

	if shard.tx.inEach {
		panic("cardinal: Cmds.Each called inside Cmds.Each")
	}

	if shard.tx.updating > 0 {
		panic("cardinal: Cmds.Each called inside Write.Update")
	}

	shard.tx.inEach = true

	for i := range c.queue.items {
		item := &c.queue.items[i]
		if item.done {
			continue
		}

		shard.openSavepoint(c.ctx)

		err := f(item.cmd)
		if err != nil {
			shard.rollbackSavepoint(c.ctx)
			shard.replyError(&shard.replies[item.reply], err)
		} else {
			shard.closeSavepoint(c.ctx)
		}

		item.done = true
	}

	shard.tx.inEach = false
}

// Len returns how many commands of type T arrived this tick.
func (c Cmds[T]) Len() int {
	return len(c.queue.items)
}

func (Cmds[T]) bindField(b *systemBinder, field reflect.Value) error {
	goType := reflect.TypeFor[T]()

	raw, ok := b.shard.cmdsByType[goType]
	if !ok {
		return fmt.Errorf("%w: command %s", ErrUndeclaredType, goType.String())
	}

	q, ok := raw.(*cmdQueue[T])
	if !ok {
		return fmt.Errorf("%w: command %s type mismatch", ErrInvalidType, goType.String())
	}

	if b.init {
		return fmt.Errorf("%w: an Init system cannot hold Cmds[%s]", ErrInvalidSystem, goType.String())
	}

	if q.handled {
		return fmt.Errorf("%w: %s", ErrDuplicateCommandHandler, q.entry.Name)
	}

	q.handled = true
	b.access.addCmd(q.entry)
	b.ctx.hasCmds = true
	field.Set(reflect.ValueOf(Cmds[T]{queue: q, ctx: b.ctx}))

	return nil
}

// ReplyCode classifies the outcome of one input.
type ReplyCode string

// Reply codes.
const (
	// CodeOK: the input was accepted. For a command, its effects are in this tick's ChangeSet.
	CodeOK ReplyCode = "ok"
	// CodeRejected: the command's system rejected it with Reject. Message is the game's message.
	CodeRejected ReplyCode = "rejected"
	// CodeInternal: the command's system returned some other error. Message says nothing about it.
	CodeInternal ReplyCode = "internal"
	// CodeUnhandled: the command's system never reached it. Err is ErrUnhandled.
	CodeUnhandled ReplyCode = "unhandled"
	// CodeForbidden: the sender's kind may not send this input. Err is ErrSenderNotAllowed.
	CodeForbidden ReplyCode = "forbidden"
	// CodeUnknown: the body is not a registered command or external signal. Err is ErrUnknownInput.
	CodeUnknown ReplyCode = "unknown"
)

const internalMessage = "internal error"

// Reply is the outcome of one input. TickResult.Replies has one per input, in input order.
type Reply struct {
	Seq    uint64
	Sender Identity
	Code   ReplyCode
	// Message is what the sender may be told. For CodeInternal it is redacted.
	Message string
	// Err is the underlying error, for the host's log. It is nil for CodeOK.
	Err error
}

// OK reports whether the input was accepted.
func (r Reply) OK() bool {
	return r.Code == CodeOK
}

// refuse records why the input was not accepted.
func refuse(r *Reply, code ReplyCode, message string, err error) {
	r.Code, r.Message, r.Err = code, message, err
}

// replyError turns the error a command's system returned into the command's reply: a rejection is
// shown to the client, anything else is reported as an internal error with its text kept back.
func (s *Shard) replyError(r *Reply, err error) {
	// The target lives in the shard so that errors.As does not allocate one per rejection.
	// A nil *RejectionError returned as an error is not a rejection: there is no message to show.
	if errors.As(err, &s.rejection) && s.rejection != nil {
		refuse(r, CodeRejected, s.rejection.Message, err)
		s.rejection = nil

		return
	}

	refuse(r, CodeInternal, internalMessage, err)
}
