// Package cardinal implements a clean-room spike of the ideal Cardinal game-shard runtime.
package cardinal

import (
	"errors"
	"fmt"
	"time"
)

// DefaultTickRate is the fixed tick rate used when ShardOptions.TickRate is omitted.
const DefaultTickRate = 20

// Registration and runtime sentinel errors.
var (
	ErrEmptyModuleName         = errors.New("cardinal: module name must not be empty")
	ErrDuplicateModule         = errors.New("cardinal: duplicate module name")
	ErrDuplicateType           = errors.New("cardinal: duplicate type registration")
	ErrUndeclaredType          = errors.New("cardinal: system references undeclared type")
	ErrInvalidType             = errors.New("cardinal: invalid registered type")
	ErrInvalidSystem           = errors.New("cardinal: invalid system definition")
	ErrUnexportedField         = errors.New("cardinal: system handle field must be exported")
	ErrDuplicateCommandHandler = errors.New("cardinal: command type handled by more than one system")
	ErrTickPanicked            = errors.New("cardinal: system panicked during tick")
	ErrInvalidEntity           = errors.New("cardinal: entity is not alive")
	ErrUnregisteredCommand     = errors.New("cardinal: command type is not registered")
	ErrUnregisteredComponent   = errors.New("cardinal: component type is not registered")
	ErrUnregisteredSingleton   = errors.New("cardinal: singleton type is not registered")
)

// Entity is a generational 64-bit ID. The wire always carries all 64 bits.
// The low 32 bits encode the dense slot index; the high 32 bits encode a 1-based generation,
// so Entity(0) is always invalid.
type Entity uint64

const entityIndexMask = 0xFFFFFFFF

// IsZero reports whether e is the invalid zero Entity.
func (e Entity) IsZero() bool {
	return e == 0
}

func makeEntity(index, gen uint32) Entity {
	return Entity(uint64(gen)<<32 | uint64(index))
}

func entityIndex(e Entity) uint32 {
	return uint32(e & entityIndexMask)
}

func entityGen(e Entity) uint32 {
	return uint32(e >> 32)
}

// TickNum counts fixed ticks since the shard started.
type TickNum uint64

// Tick is passed to every system.
type Tick struct {
	Number TickNum
	dt     time.Duration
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

// Identity is the verified sender of a command.
type Identity string

// Option configures a table, command, or event.
type Option interface {
	option()
}

// Visibility controls which clients receive state diffs for a table or singleton.
type Visibility uint8

func (Visibility) option() {}

// Visibility options for state. Declared as constants so they are immutable and lint-clean.
const (
	Private Visibility = iota // server only (zero-value default)
	Public                    // clients whose interest set holds the entity
	Owner                     // only the entity's owning identity
)

// String returns the human-readable visibility label.
func (v Visibility) String() string {
	switch v {
	case Private:
		return "private"
	case Public:
		return "public"
	case Owner:
		return "owner"
	default:
		return "unknown"
	}
}

type aboutOption[E any] struct {
	fn func(E) Entity
}

func (aboutOption[E]) option() {}

// About routes an event to clients that can see the returned entity.
func About[E any](f func(E) Entity) Option {
	return aboutOption[E]{fn: f}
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
