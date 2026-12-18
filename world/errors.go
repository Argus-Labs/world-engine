package world

import (
	"errors"
	"fmt"
)

// Registration errors. [New] returns them, joined, when the factory registered something invalid.
var (
	// ErrInvalidName reports a wire name that is not dotted identifiers such as "player.State".
	ErrInvalidName = errors.New("world: invalid wire name")
	// ErrDuplicateName reports a wire name registered twice.
	ErrDuplicateName = errors.New("world: duplicate wire name")
	// ErrDuplicateType reports a Go type registered under two wire names.
	ErrDuplicateType = errors.New("world: duplicate type registration")
	// ErrInvalidType reports a registered Go type that cannot travel on the wire.
	ErrInvalidType = errors.New("world: type is not wire-encodable")
	// ErrInvalidOption reports an option that does not apply to what it was given to, or is repeated.
	ErrInvalidOption = errors.New("world: option does not apply")
	// ErrInvalidTickRate reports a tick rate with no interval: see [TickInterval].
	ErrInvalidTickRate = errors.New("world: the tick rate has no interval")
	// ErrInvalidLimits reports invalid [OutboxLimits].
	ErrInvalidLimits = errors.New("world: invalid outbox limits")
	// ErrInvalidOptions reports a [New] call given more than one [Options].
	ErrInvalidOptions = errors.New("world: invalid options")
	// ErrNoGame reports a factory that is nil or returned no game.
	ErrNoGame = errors.New("world: the factory returned no game")
)

// Runtime errors.
var (
	// ErrTickPanicked is wrapped by the [PanicError] a tick, a Do or a Load returns when game code
	// panics. Nothing the panicking call did is committed, and the world is halted.
	ErrTickPanicked = errors.New("world: tick panicked")
	// ErrHalted is returned by every call that needs a consistent state after a panic left the
	// world half way through a change, or a Load failed part way. Load a state to continue.
	ErrHalted = errors.New("world: halted")
	// ErrBusy is returned by a call made on a world from inside one of its own ticks.
	ErrBusy = errors.New("world: called from inside a tick")
	// ErrClosed is returned by a call made on a closed world.
	ErrClosed = errors.New("world: closed")
	// ErrStarted reports a BindCodecs call on a world that has already ticked or loaded state.
	ErrStarted = errors.New("world: the world has started")
	// ErrUnhandled is the reply error of a command no typed reader visited.
	ErrUnhandled = errors.New("world: command was not handled")
	// ErrSenderNotAllowed is the reply error of an input whose sender kind its type does not accept.
	ErrSenderNotAllowed = errors.New("world: sender is not allowed to send this input")
	// ErrUnknownInput is the reply error of an input whose body is not a registered command or input.
	ErrUnknownInput = errors.New("world: input type is not a registered command or input")
	// ErrInvalidState reports a [StateSource] that does not describe a valid world state.
	ErrInvalidState = errors.New("world: invalid state")
	// ErrInvalidPayload reports encoded bytes a codec could not decode.
	ErrInvalidPayload = errors.New("world: invalid payload")
	// ErrInvalidOutboxID reports text that is not an [OutboxID].
	ErrInvalidOutboxID = errors.New("world: invalid outbox ID")
	// ErrOutboxFull is what PostDurable returns when the outboxes already hold as many messages, or
	// as many bytes, for the destination as [OutboxLimits] allow. Nothing is posted.
	ErrOutboxFull = errors.New("world: the outbox holds all it may for this destination")
	// ErrMessageTooLarge is what PostDurable returns for a message larger than
	// [OutboxLimits.MessageBytes]. Nothing is posted.
	ErrMessageTooLarge = errors.New("world: the message is larger than the outbox allows")
)

// RejectionError is an expected command rejection whose message the sending client is shown.
type RejectionError struct {
	Message string
}

// Error implements error.
func (e *RejectionError) Error() string {
	return e.Message
}

// Reject builds the error a client sees when a command is rejected.
func Reject(msg string) error {
	return &RejectionError{Message: msg}
}

// Rejectf builds a formatted command rejection error.
func Rejectf(format string, args ...any) error {
	return &RejectionError{Message: fmt.Sprintf(format, args...)}
}

// IsRejection reports whether err is a client-facing command rejection created by [Reject].
func IsRejection(err error) bool {
	rej, ok := errors.AsType[*RejectionError](err)
	return ok && rej != nil
}

// PanicError is the error a tick, a Do or a Load returns when game code panics. It unwraps to
// [ErrTickPanicked] and, when the panic value is an error, to that error too.
//
// Nothing the panicking call did is committed: no tick number, ChangeSet or reply comes out of it.
// What it wrote before the panic is not undone either, so the world is halted until a Load
// replaces its state. A host halts the shard and restarts it from its last snapshot.
type PanicError struct {
	// Phase is the innermost [Context.Phase] running when the panic happened, or the lifecycle
	// step outside any phase: "init", "update", "do", "restore", "reset" or "commit".
	Phase string
	// Panic is the recovered value.
	Panic any
	// Stack is the panicking goroutine's stack, for the host's log.
	Stack []byte
}

// Error implements error.
func (e *PanicError) Error() string {
	return fmt.Sprintf("%s in phase %q: %v", ErrTickPanicked.Error(), e.Phase, e.Panic)
}

// Unwrap makes [errors.Is] match ErrTickPanicked and, when the panic value is an error, that error.
func (e *PanicError) Unwrap() []error {
	if err, ok := e.Panic.(error); ok {
		return []error{ErrTickPanicked, err}
	}

	return []error{ErrTickPanicked}
}
