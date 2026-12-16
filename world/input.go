package world

import (
	"errors"
	"reflect"
	"slices"
)

// Input is one admitted input: a command, a value of an External signal, or an [OutboxAck].
type Input struct {
	// Sender is the verified identity the input came from.
	Sender Identity
	// Seq is the sender's sequence number. The core copies it into the Reply and gives it no
	// other meaning.
	Seq uint64
	// Body is a value of a registered command type, of an External signal type or an OutboxAck, or
	// a pointer to one. Tick copies what a pointer points at before any system runs and does not
	// keep the pointer, so a host can decode inputs into pooled values, pass their addresses
	// without boxing each one, and reuse them once Tick returns. A nil pointer is refused like an
	// unknown type.
	Body any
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

// Tick delivers each input to a command queue, a signal stream or the outbox acknowledgement handler.
type inputTarget interface {
	senders() Senders
	// admit queues body, which is a value of the target's type or a pointer to one and arrived as
	// input number reply. It copies what a pointer points at, and reports false for a nil pointer.
	admit(sender Identity, body any, reply int) bool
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

// admit clears what the last tick left in the buffers and delivers this tick's inputs.
func (s *World) admit(inputs []Input, lone bool) {
	for _, sig := range s.signals {
		sig.reset()
	}

	for _, ev := range s.events {
		ev.truncate(0)
	}

	s.acks = s.acks[:0]
	s.replies = slices.Grow(s.replies[:0], len(inputs))[:len(inputs)]

	for i := range inputs {
		in := &inputs[i]
		reply := &s.replies[i]
		*reply = Reply{Seq: in.Seq, Sender: in.Sender, Code: CodeOK}

		target, ok := s.inputs[reflect.TypeOf(in.Body)]
		if !ok && lone {
			target, ok = s.loneSignal(in)
		}

		switch {
		case !ok:
			refuse(reply, CodeUnknown, "unknown input type", ErrUnknownInput)
		case target.senders()&in.Sender.kind() == 0:
			refuse(reply, CodeForbidden, "sender is not allowed", ErrSenderNotAllowed)
		case !target.admit(in.Sender, in.Body, i):
			refuse(reply, CodeUnknown, "input body is a nil pointer", errNilInput)
		}
	}
}

// loneSignal finds the stream of a signal that is not External for an input of a TickSystem tick.
// Only the host may stand in for the system that would have sent it.
func (s *World) loneSignal(in *Input) (inputTarget, bool) {
	if in.Sender != HostIdentity || in.Body == nil {
		return nil, false
	}

	typ := reflect.TypeOf(in.Body)
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	sig, ok := s.signalsByType[typ]
	if !ok {
		return nil, false
	}

	return hostOnly{sig}, true
}

// hostOnly is a signal stream as an input target that takes values from the host alone, whatever
// the signal's From says: a signal that is not External has none.
type hostOnly struct{ anySignal }

func (hostOnly) senders() Senders { return Host }

// refuse records why the input was not accepted.
func refuse(r *Reply, code ReplyCode, message string, err error) {
	r.Code, r.Message, r.Err = code, message, err
}

// replyError turns the error a command's system returned into the command's reply: a rejection is
// shown to the client, anything else is reported as an internal error with its text kept back.
func (s *World) replyError(r *Reply, err error) {
	// The target lives in the world so that errors.As does not allocate one per rejection.
	// A nil *RejectionError returned as an error is not a rejection: there is no message to show.
	if errors.As(err, &s.rejection) && s.rejection != nil {
		refuse(r, CodeRejected, s.rejection.Message, err)
		s.rejection = nil

		return
	}

	refuse(r, CodeInternal, internalMessage, err)
}
