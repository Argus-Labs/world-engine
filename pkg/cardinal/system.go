package cardinal

import (
	"iter"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/command"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/ecs"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/rotisserie/eris"
)

// EntityID identifies an entity in this world. It pairs the entity's index with a generation that
// advances when the entity is destroyed, so an ID kept past that point, in a component field, a map
// key, a command or a client, stops resolving instead of referring to a later entity that reuses the
// index: lookups report the entity as not found, exactly as for a destroyed one. The zero ID never
// refers to an entity. Store the full 64-bit value; converting it to a narrower integer drops the
// generation. A stored ID is not removed with its entity, so delete map keys and other references in
// the system that destroys the entity.
type EntityID = ecs.EntityID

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
// Options
// -------------------------------------------------------------------------------------------------

// systemConfig holds all configurable options for system registration.
type systemConfig struct {
	// The phase of the update cycle the system runs in.
	phase ecs.Phase
	// Optional explicit system name (useful for closures constructed by a factory).
	name string
}

// SystemOption is a function that configures a systemConfig.
type SystemOption func(*systemConfig)

// Phase is the stage of the update cycle a system runs in. Systems in a phase run in the order
// they were registered.
type Phase = ecs.Phase

// SystemHook is the former name of Phase.
//
// Deprecated: Use Phase.
type SystemHook = Phase

const (
	// PreUpdate runs before the main update.
	PreUpdate = ecs.PreUpdate
	// Update runs during the main update phase.
	Update = ecs.Update
	// PostUpdate runs after the main update.
	PostUpdate = ecs.PostUpdate
	// Init runs once during world initialization.
	Init = ecs.Init
)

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
// Commands
// -------------------------------------------------------------------------------------------------

// CommandContext is a command and its sender. The sender is a player, whose ID Cardinal takes from
// the client's auth token, or another shard that called SendToShard. Ask which with Player or Shard:
//
//	if player, ok := cmd.Player(); ok {
//		results.SendTo(player, Result{OK: true})
//	}
type CommandContext[T any] struct {
	Payload T
	sender  command.Sender
}

// Sender returns the player ID or the sending shard's address. Use it when any sender will do, such
// as in logs.
func (c CommandContext[T]) Sender() string { return c.sender.ID() }

// Player returns the ID of the player who sent the command, or false if a shard sent it.
func (c CommandContext[T]) Player() (string, bool) { return c.sender.Player() }

// Shard returns the sending shard's address ("project.shard"), or false if a player sent it.
func (c CommandContext[T]) Shard() (string, bool) { return c.sender.Shard() }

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
