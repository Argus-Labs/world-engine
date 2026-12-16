package world

import (
	"errors"
	"fmt"
)

// ErrWorldStarted means that serving would discard an in-memory simulation.
var ErrWorldStarted = errors.New("world: cannot serve a world already started in memory")

var (
	// ErrInvalidOutboxID reports text that is not an OutboxID.
	ErrInvalidOutboxID = errors.New("world: invalid outbox ID")
	// ErrOutboxFull is what Post.To returns when the outboxes already hold as many messages, or as
	// many bytes, for the destination as Options.Outbox allows. Nothing is posted.
	ErrOutboxFull = errors.New("world: the outbox holds all it may for this destination")
	// ErrMessageTooLarge is what Post.To returns for a message larger than
	// OutboxLimits.MessageBytes. Nothing is posted.
	ErrMessageTooLarge = errors.New("world: the message is larger than the outbox allows")
	// ErrInvalidLimits reports invalid OutboxLimits.
	ErrInvalidLimits = errors.New("world: invalid outbox limits")
)

// Registration errors, returned during world initialization.
var (
	ErrEmptyModuleName         = errors.New("world: module name must not be empty")
	ErrDuplicateModule         = errors.New("world: duplicate module name")
	ErrDuplicateType           = errors.New("world: duplicate type registration")
	ErrUndeclaredType          = errors.New("world: system references undeclared type")
	ErrInvalidType             = errors.New("world: invalid registered type")
	ErrNotValueClosed          = errors.New("world: type is not value-closed")
	ErrUnexportedStateField    = errors.New("world: state and message types must not have unexported fields")
	ErrInvalidOption           = errors.New("world: option does not apply")
	ErrInvalidSystem           = errors.New("world: invalid system definition")
	ErrUnexportedField         = errors.New("world: system handle field must be exported")
	ErrDuplicateCommandHandler = errors.New("world: command type handled by more than one system")
	ErrCommandWithoutHandler   = errors.New("world: command type has no system holding Cmds for it")
	ErrDuplicateQueueDrainer   = errors.New("world: queue drained by more than one system")
	ErrQueueWithoutDrainer     = errors.New("world: queue has no system holding Drain for it")
	ErrUnknownStage            = errors.New("world: unknown stage")
	ErrUnstagedSystem          = errors.New("world: system has no stage but the world declares stages")
	ErrSignalNeverRead         = errors.New("world: signal is sent but no later system receives it")
	ErrSignalNeverSent         = errors.New("world: signal is received but no earlier system sends it")
	ErrInitFailed              = errors.New("world: init system panicked")
	ErrInvalidTickRate         = errors.New("world: the tick rate has no interval")
	ErrInvalidManifest         = errors.New("world: missing module or game definition")
)

// Runtime errors.
var (
	// ErrUnhandled is the reply to a command its system never reached with Cmds.Each.
	ErrUnhandled = errors.New("world: command was not handled")
	// ErrTickAborted wraps the error Tick returns when a system panics. State is as before the tick.
	ErrTickAborted = errors.New("world: tick aborted")
	// ErrShardHalted is returned by a host that stopped a shard after repeated aborts.
	ErrShardHalted = errors.New("world: shard halted")
	// ErrSenderNotAllowed is the reply to an input whose sender kind its type does not accept.
	ErrSenderNotAllowed = errors.New("world: sender is not allowed to send this input")
	// ErrUnknownInput is the reply to an input whose body is neither a command nor an external signal.
	ErrUnknownInput = errors.New("world: input type is not a registered command or external signal")
	// ErrInvalidEntity reports a setup edit on an entity that is not alive.
	ErrInvalidEntity = errors.New("world: entity is not alive")
	// ErrUnregisteredComponent reports a setup edit naming a type that is not a registered component.
	ErrUnregisteredComponent = errors.New("world: component type is not registered")
	// ErrUnregisteredSingleton reports a setup edit naming a type that is not a registered singleton.
	ErrUnregisteredSingleton = errors.New("world: singleton type is not registered")
	// ErrUnregisteredQueue reports a setup edit naming a type that is not a registered queue.
	ErrUnregisteredQueue = errors.New("world: queue type is not registered")
	// ErrInvalidState reports a StateSource or Checkpoint that does not describe a valid world state.
	ErrInvalidState = errors.New("world: invalid state")
	// ErrUnknownSystem reports a TickSystem call naming a system that is not scheduled.
	ErrUnknownSystem = errors.New("world: unknown system")
)

// errNilInput is the reply to an input whose body is a nil pointer.
var errNilInput = fmt.Errorf("%w: the body is a nil pointer", ErrUnknownInput)

// RejectionError is an expected command rejection returned to the sending client.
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

// IsRejection reports whether err is a client-facing command rejection created by Reject.
func IsRejection(err error) bool {
	rej, ok := errors.AsType[*RejectionError](err)
	return ok && rej != nil
}

// AbortError is the error Tick returns when a system panics. It unwraps to ErrTickAborted.
type AbortError struct {
	// System is the wire name of the system that panicked.
	System string
	// Panic is the recovered value.
	Panic any
	// Stack is the panicking goroutine's stack, for the host's log.
	Stack []byte
}

// Error implements error.
func (e *AbortError) Error() string {
	return fmt.Sprintf("%s: system %s panicked: %v", ErrTickAborted.Error(), e.System, e.Panic)
}

// Unwrap makes [errors.Is] match ErrTickAborted.
func (e *AbortError) Unwrap() error {
	return ErrTickAborted
}
