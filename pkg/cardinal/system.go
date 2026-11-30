package cardinal

import (
	"iter"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/rotisserie/eris"
)

// System is a unit of game logic that runs once per tick phase. Run receives the world it was
// registered with; component, command, event, and system-event handles live as fields on the
// implementing struct (or are captured by functions registered with World.AddSystem).
type System interface {
	Run(w *World)
}

// ErrWorldStarted is the panic value of every Register* / AddSystem method once init has run the
// first system. Registration mutates tables that systems read (component stores, command queues,
// event and system event registries), so it must finish before StartGame and cannot happen inside
// a system. This is a plain panic, not assert.That, so it also fires in release builds.
var ErrWorldStarted = eris.New(
	"cannot register after the world has started; register before StartGame and outside systems")

// -------------------------------------------------------------------------------------------------
// Phases & system metadata
// -------------------------------------------------------------------------------------------------

// Phase is the stage of the update cycle a system runs in. Systems in a phase run in the order
// they were registered.
type Phase uint8

// SystemHook is the former name of Phase.
//
// Deprecated: Use Phase.
type SystemHook = Phase

const (
	// PreUpdate runs before the main update.
	PreUpdate Phase = 0
	// Update runs during the main update phase.
	Update Phase = 1
	// PostUpdate runs after the main update.
	PostUpdate Phase = 2
	// Init runs once during world initialization.
	Init Phase = 3
)

type systemMetadata struct {
	name string
	fn   func()
}

type systemInfo struct {
	id   int
	name string
}

type scheduleInfo struct {
	phase   Phase
	systems []systemInfo
}

// -------------------------------------------------------------------------------------------------
// Options
// -------------------------------------------------------------------------------------------------

// systemConfig holds all configurable options for system registration.
type systemConfig struct {
	// The phase of the update cycle the system runs in.
	phase Phase
	// Optional explicit system name (useful for closures constructed by a factory).
	name string
}

// SystemOption is a function that configures a systemConfig.
type SystemOption func(*systemConfig)

// WithPhase sets the phase a system runs in. Systems without it run in Update.
func WithPhase(phase Phase) SystemOption {
	return func(cfg *systemConfig) { cfg.phase = phase }
}

// WithName overrides the system name recorded in scheduler introspection and traces.
// Useful with World.AddSystem when a factory registers multiple closures from the same function.
func WithName(name string) SystemOption {
	return func(cfg *systemConfig) { cfg.name = name }
}

// WithHook is the former name of WithPhase.
//
// Deprecated: Use WithPhase.
func WithHook(phase Phase) SystemOption {
	return WithPhase(phase)
}

// -------------------------------------------------------------------------------------------------
// Inter-Shard Commands
// -------------------------------------------------------------------------------------------------

// OtherWorld is a type that represents the address of an external service.
type OtherWorld struct {
	Project string
	ShardID string
}

// -------------------------------------------------------------------------------------------------
// Re-exported optional immutable types
// -------------------------------------------------------------------------------------------------

// Slice is world-engine's persistent sequence with copy-on-write semantics, re-exported for games
// that want structural sharing or snapshot-cheap clones. Plain Go slices ([]T) are also supported
// directly in components.
type Slice[T any] = immutable.Slice[T]

// SliceOf returns a Slice holding a copy of items. See immutable.SliceOf.
func SliceOf[T any](items ...T) Slice[T] { return immutable.SliceOf(items...) }

// Map is world-engine's persistent sorted map, re-exported for games that want deterministic
// ordered iteration or cheap structural copies. Plain Go maps (map[K]V with string or integer keys)
// are also supported directly in components.
type Map[K immutable.Key, V any] = immutable.Map[K, V]

// MapFrom returns a Map holding every pair in seq, the last value winning for a repeated key. See
// immutable.MapFrom.
func MapFrom[K immutable.Key, V any](seq iter.Seq2[K, V]) Map[K, V] { return immutable.MapFrom(seq) }
