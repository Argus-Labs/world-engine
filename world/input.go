package world

import (
	"iter"
	"reflect"
	"slices"
)

// Input is a non-player inbound message type: from the host, a platform link or another shard.
// Create one with [NewInput] inside a [Factory]. Inputs have no verdicts: an admitted input is
// accepted ([CodeOK]), and is never seen by [Context.ForEachPlayerCommand] nor replied to with
// [CodeUnhandled].
type Input[T any] struct {
	q *inputQueue[T]
}

// NewInput registers an input of T under the wire name name. It takes From; the default is Host,
// and From(Host|Shards) admits inputs from other shards too.
func NewInput[T any](reg *Registry, name string, opts ...Option) Input[T] {
	entry := register[T](reg, name, KindInput, opts)
	w := reg.w
	q := &inputQueue[T]{entry: entry}

	if w.byName[name] == entry {
		w.inputQueues = append(w.inputQueues, q)
		w.inputs[entry.Type] = q
		w.inputs[reflect.PointerTo(entry.Type)] = q
	}

	return Input[T]{q: q}
}

// All yields this tick's inputs of type T in arrival order.
func (in Input[T]) All(_ *Context) iter.Seq[In[T]] {
	q := in.q

	return func(yield func(In[T]) bool) {
		for _, item := range q.items {
			if !yield(item) {
				return
			}
		}
	}
}

// In is one admitted input with its verified sender.
type In[T any] struct {
	Sender Identity
	Body   T
}

type inputQueue[T any] struct {
	entry *SchemaEntry
	items []In[T]
}

func (q *inputQueue[T]) senders() Senders { return q.entry.Senders }

func (q *inputQueue[T]) admit(_ *World, sender Identity, body any, _ int) bool {
	v, ok := inputBody[T](body)
	if ok {
		q.items = append(q.items, In[T]{Sender: sender, Body: v})
	}

	return ok
}

func (q *inputQueue[T]) clearItems() {
	clear(q.items)
	q.items = q.items[:0]
}

// InputItem is one input handed to [World.Tick]: a command or an input with its verified sender.
type InputItem struct {
	// Sender is the verified identity the input came from.
	Sender Identity
	// Seq is the sender's sequence number. The world copies it into the Reply and gives it no
	// other meaning.
	Seq uint64
	// Body is a value of a registered command or input type, or a pointer to one. The world copies
	// what a pointer points at before the tick runs; the slices and maps inside are kept, so a host
	// must not reuse their storage.
	Body any
	// Durable is set for an input a link must not acknowledge to its broker before a snapshot
	// holds its effects. Admitting one sets [TickResult.SnapshotNeeded].
	Durable bool
}

// ReplyCode classifies the outcome of one input.
type ReplyCode string

// Reply codes.
const (
	// CodeOK: the input was accepted.
	CodeOK ReplyCode = "ok"
	// CodeRejected: game code rejected the command. Message is the game's message.
	CodeRejected ReplyCode = "rejected"
	// CodeInternal: game code failed the command. Message is empty; Err is the error.
	CodeInternal ReplyCode = "internal"
	// CodeUnhandled: no typed reader visited the command. Err is ErrUnhandled.
	CodeUnhandled ReplyCode = "unhandled"
	// CodeForbidden: the sender's kind may not send this input. Err is ErrSenderNotAllowed.
	CodeForbidden ReplyCode = "forbidden"
	// CodeUnknown: the body is not a registered command or input. Err is ErrUnknownInput.
	CodeUnknown ReplyCode = "unknown"
)

// Reply is the outcome of one input. TickResult.Replies has one per input, in input order.
type Reply struct {
	Seq    uint64
	Sender Identity
	Code   ReplyCode
	// Message is what the sender may be told. It is empty for CodeInternal.
	Message string
	// Err is the underlying error, for the host's log. It is nil for CodeOK.
	Err error
}

// OK reports whether the input was accepted.
func (r Reply) OK() bool {
	return r.Code == CodeOK
}

// inputTarget is where a tick delivers an input: a command queue or an input queue.
type inputTarget interface {
	senders() Senders
	// admit queues body, a value of the target's type or a pointer to one that arrived as input
	// number reply. It reports false for a nil pointer.
	admit(w *World, sender Identity, body any, reply int) bool
}

// inputBody copies an input body out of the interface it arrived in. The world found the target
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

// admit delivers a tick's inputs and builds their replies.
func (w *World) admit(inputs []InputItem) {
	w.replies = slices.Grow(w.replies[:0], len(inputs))[:len(inputs)]

	for i := range inputs {
		in := &inputs[i]
		reply := &w.replies[i]
		*reply = Reply{Seq: in.Seq, Sender: in.Sender, Code: CodeOK}

		if in.Durable {
			w.snapshotNeeded = true
		}

		target, ok := w.inputs[reflect.TypeOf(in.Body)]

		switch {
		case !ok:
			refuse(reply, CodeUnknown, "unknown input type", ErrUnknownInput)
		case target.senders()&in.Sender.kind() == 0:
			refuse(reply, CodeForbidden, "sender is not allowed", ErrSenderNotAllowed)
		case !target.admit(w, in.Sender, in.Body, i):
			refuse(reply, CodeUnknown, "input body is a nil pointer", ErrUnknownInput)
		}
	}
}

// refuse records why an input was not accepted.
func refuse(r *Reply, code ReplyCode, message string, err error) {
	r.Code, r.Message, r.Err = code, message, err
}
