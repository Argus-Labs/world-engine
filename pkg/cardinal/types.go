package cardinal

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// DefaultTickRate is the fixed tick rate used when ShardOptions.TickRate is omitted.
const DefaultTickRate = 20

// MaxTickRate is the greatest tick rate a shard can have: a tick every nanosecond, the shortest
// interval a [time.Duration] holds. At a greater rate a tick's interval would be zero.
const MaxTickRate = int(time.Second)

// TickInterval returns the fixed interval of a tick at rate ticks per second, zero meaning
// DefaultTickRate. A rate that is negative or above MaxTickRate has no interval, and is an error
// that wraps [ErrInvalidTickRate]: NewShard returns it, and a host or a tool that takes a rate
// checks it with this before it starts anything.
func TickInterval(rate int) (time.Duration, error) {
	switch {
	case rate == 0:
		rate = DefaultTickRate
	case rate < 0 || rate > MaxTickRate:
		return 0, fmt.Errorf("%w: %d ticks a second: want 1 to %d, or 0 for the default of %d",
			ErrInvalidTickRate, rate, MaxTickRate, DefaultTickRate)
	}

	return time.Second / time.Duration(rate), nil
}

// Registration errors, returned by NewShard.
var (
	ErrEmptyModuleName         = errors.New("cardinal: module name must not be empty")
	ErrDuplicateModule         = errors.New("cardinal: duplicate module name")
	ErrDuplicateType           = errors.New("cardinal: duplicate type registration")
	ErrUndeclaredType          = errors.New("cardinal: system references undeclared type")
	ErrInvalidType             = errors.New("cardinal: invalid registered type")
	ErrNotValueClosed          = errors.New("cardinal: type is not value-closed")
	ErrUnexportedStateField    = errors.New("cardinal: state and message types must not have unexported fields")
	ErrInvalidOption           = errors.New("cardinal: option does not apply")
	ErrInvalidSystem           = errors.New("cardinal: invalid system definition")
	ErrUnexportedField         = errors.New("cardinal: system handle field must be exported")
	ErrDuplicateCommandHandler = errors.New("cardinal: command type handled by more than one system")
	ErrCommandWithoutHandler   = errors.New("cardinal: command type has no system holding Cmds for it")
	ErrDuplicateQueueDrainer   = errors.New("cardinal: queue drained by more than one system")
	ErrQueueWithoutDrainer     = errors.New("cardinal: queue has no system holding Drain for it")
	ErrUnknownStage            = errors.New("cardinal: unknown stage")
	ErrUnstagedSystem          = errors.New("cardinal: system has no stage but the shard declares stages")
	ErrSignalNeverRead         = errors.New("cardinal: signal is sent but no later system receives it")
	ErrSignalNeverSent         = errors.New("cardinal: signal is received but no earlier system sends it")
	ErrInitFailed              = errors.New("cardinal: init system panicked")
	ErrInvalidTickRate         = errors.New("cardinal: the tick rate has no interval")
)

// Runtime errors.
var (
	// ErrUnhandled is the reply to a command its system never reached with Cmds.Each.
	ErrUnhandled = errors.New("cardinal: command was not handled")
	// ErrTickAborted wraps the error Tick returns when a system panics. State is as before the tick.
	ErrTickAborted = errors.New("cardinal: tick aborted")
	// ErrShardHalted is returned by a host that stopped a shard after repeated aborts.
	ErrShardHalted = errors.New("cardinal: shard halted")
	// ErrSenderNotAllowed is the reply to an input whose sender kind its type does not accept.
	ErrSenderNotAllowed = errors.New("cardinal: sender is not allowed to send this input")
	// ErrUnknownInput is the reply to an input whose body is neither a command nor an external signal.
	ErrUnknownInput = errors.New("cardinal: input type is not a registered command or external signal")
	// ErrInvalidEntity reports a setup edit on an entity that is not alive.
	ErrInvalidEntity = errors.New("cardinal: entity is not alive")
	// ErrUnregisteredComponent reports a setup edit naming a type that is not a registered component.
	ErrUnregisteredComponent = errors.New("cardinal: component type is not registered")
	// ErrUnregisteredSingleton reports a setup edit naming a type that is not a registered singleton.
	ErrUnregisteredSingleton = errors.New("cardinal: singleton type is not registered")
	// ErrUnregisteredQueue reports a setup edit naming a type that is not a registered queue.
	ErrUnregisteredQueue = errors.New("cardinal: queue type is not registered")
	// ErrInvalidState reports a StateSource or Checkpoint that does not describe a valid shard state.
	ErrInvalidState = errors.New("cardinal: invalid state")
	// ErrUnknownSystem reports a TickSystem call naming a system that is not scheduled.
	ErrUnknownSystem = errors.New("cardinal: unknown system")
)

// errNilInput is the reply to an input whose body is a nil pointer.
var errNilInput = fmt.Errorf("%w: the body is a nil pointer", ErrUnknownInput)

// List is the only variable-length list a state or message type may hold.
type List[T any] = immutable.Slice[T]

// Map is the only lookup table a state or message type may hold. It iterates in key order.
type Map[K immutable.Key, V any] = immutable.Map[K, V]

// ListOf returns a List holding a copy of items.
func ListOf[T any](items ...T) List[T] {
	return immutable.SliceOf(items...)
}

const (
	entityGenBits = 32
	entityGenMask = 1<<entityGenBits - 1
)

// Entity is a generational 64-bit ID, index<<32 | generation. Generations start at 1, so the zero
// Entity is never valid. Both words always travel together: a client that truncates an Entity to
// 32 bits keeps the generation and collides on its second entity rather than on a later slot reuse.
type Entity uint64

// IsZero reports whether e is the invalid zero Entity.
func (e Entity) IsZero() bool {
	return e == 0
}

// Index returns the slot index, the high word.
func (e Entity) Index() uint32 {
	return uint32(e >> entityGenBits)
}

// Generation returns the slot's generation when e was spawned, the low word.
func (e Entity) Generation() uint32 {
	return uint32(e & entityGenMask)
}

// String prints index and generation as "12v3".
func (e Entity) String() string {
	return strconv.FormatUint(uint64(e.Index()), 10) + "v" + strconv.FormatUint(uint64(e.Generation()), 10)
}

func makeEntity(index, gen uint32) Entity {
	return Entity(uint64(index)<<entityGenBits | uint64(gen))
}

// TickNum counts fixed ticks since genesis.
type TickNum uint64

// Tick is passed to every system.
type Tick struct {
	Number  TickNum
	dt      time.Duration
	genesis int64 // Unix nanoseconds
}

// Duration returns the fixed duration of one tick.
func (t Tick) Duration() time.Duration {
	if t.dt <= 0 {
		return time.Second / DefaultTickRate
	}

	return t.dt
}

// Ticks converts d into whole ticks, rounded up. Non-positive durations return 0.
func (t Tick) Ticks(d time.Duration) TickNum {
	if d <= 0 {
		return 0
	}

	dt := t.Duration()
	//nolint:gosec // G115: d > 0 and dt > 0 guarantee a positive quotient.
	return TickNum((d + dt - 1) / dt)
}

// Plus returns the tick number d from now, rounded up to whole ticks.
func (t Tick) Plus(d time.Duration) TickNum {
	return t.Number + t.Ticks(d)
}

// Time returns the tick's simulated time, genesis + Number*Duration, in UTC. It depends only on
// ShardOptions and the tick number, never on the wall clock, so it is safe to use in systems.
func (t Tick) Time() time.Time {
	//nolint:gosec // G115: a shard does not run for the 292 years it takes to overflow int64 nanoseconds.
	return time.Unix(0, t.genesis+int64(t.Number)*int64(t.Duration())).UTC()
}

// Identity is the verified sender of an input, or the owner of an entity. It is one of
// "p:<sub>" for a player, "s:<project.shard>" for another shard, or "host" for the host itself.
type Identity string

// HostIdentity is the identity of inputs the host process injects on its own behalf.
const HostIdentity Identity = "host"

const (
	playerPrefix = "p:"
	shardPrefix  = "s:"
)

// PlayerIdentity returns the identity of the player with the given subject.
func PlayerIdentity(sub string) Identity {
	return Identity(playerPrefix + sub)
}

// ShardIdentity returns the identity of the shard at the given "project.shard" address.
func ShardIdentity(address string) Identity {
	return Identity(shardPrefix + address)
}

// Player returns the player's subject and true when id is a player identity, or "" and false.
func (id Identity) Player() (string, bool) {
	return cutPrefix(id, playerPrefix)
}

// Shard returns the shard's address and true when id is a shard identity, or "" and false.
func (id Identity) Shard() (string, bool) {
	return cutPrefix(id, shardPrefix)
}

func cutPrefix(id Identity, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(string(id), prefix)
	if !ok {
		return "", false
	}

	return rest, true
}

// IsHost reports whether id is the host's own identity.
func (id Identity) IsHost() bool {
	return id == HostIdentity
}

// kind classifies id for sender policy. An identity of no known kind matches no policy.
func (id Identity) kind() Senders {
	switch {
	case strings.HasPrefix(string(id), playerPrefix):
		return Players
	case strings.HasPrefix(string(id), shardPrefix):
		return Shards
	case id == HostIdentity:
		return Host
	default:
		return 0
	}
}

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
	var rej *RejectionError
	return errors.As(err, &rej)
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
