// Package world is the Slim v4 authoritative game simulation runtime.
//
// Private gameplay state lives in plain Go structs, slices, maps, or [Map]. Client-replicated state
// uses [SyncMap], [SyncVar], and [SyncPlayer] with O(changed) dirty tracking. Player commands arrive
// through [Command], host/platform inputs through [Input], and ordered server events leave through
// [Event].
package world

import "errors"

// ID is a monotonic uint64 identifier allocated by [Context.NextID]. IDs start at 1 and are never
// reused or reset across runs or restores.
type ID uint64

// IsZero reports whether id is the zero (unallocated) ID.
func (id ID) IsZero() bool { return id == 0 }

// Identity names an authenticated caller (player) or the host itself ([HostIdentity]).
type Identity string

// HostIdentity is the empty identity used by host/platform inputs and server-owned calls.
const HostIdentity Identity = ""

// IsZero reports whether id is empty ([HostIdentity]).
func (id Identity) IsZero() bool { return id == "" }

// TickNum is a monotonically increasing simulation tick number (1-based on first tick).
type TickNum uint64

// SyncKey constrains the key types supported by [SyncMap] so keys map cleanly across Go,
// TypeScript, and C#.
type SyncKey interface {
	~int8 | ~int16 | ~int32 | ~int64 | ~int |
		~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uint |
		~string
}

var (
	// ErrInvalidConfig reports invalid options passed to [New].
	ErrInvalidConfig = errors.New("world: invalid configuration")
	// ErrClosed reports operations on a world after [World.Close].
	ErrClosed = errors.New("world: closed")
	// ErrUnknownCommand reports an unknown command type ID or name.
	ErrUnknownCommand = errors.New("world: unknown command")
	// ErrAliasedMutation reports a replicated row mutated through Get without Set or Mut.
	ErrAliasedMutation = errors.New("world: aliased mutation detected without Set/Mut")
	// ErrCorruptSnapshot reports malformed engine snapshot bytes.
	ErrCorruptSnapshot = errors.New("world: corrupt engine snapshot")
)
