package command

import (
	"context"
	"maps"
	"math"
	"reflect"
	"slices"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
	"github.com/argus-labs/world-engine/pkg/micro"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rotisserie/eris"
	"go.opentelemetry.io/otel/trace"
)

// Command represents a command from a player or external system.
type Command struct {
	Name    string                // The command name
	Address *micro.ServiceAddress // Service address this command is sent to
	Sender  Sender                // Who sent the command; zero for a command this world sends
	Payload Payload               // The command payload itself
	Span    trace.SpanContext     // Span that enqueued the command; invalid when the caller was untraced
}

// Sender identifies who sent a command: a player or another shard. Only Cardinal builds one, with
// PlayerSender or ShardSender, so a received command's sender is always one of the two.
type Sender struct {
	id    string // Player ID, or the sending shard's address
	shard bool   // Whether id is a shard's address
}

// PlayerSender is the sender of a command a client sent as the authenticated player id.
func PlayerSender(id string) Sender {
	assert.That(id != "", "player sender has empty ID")
	return Sender{id: id}
}

// ShardSender is the sender of a command the service at address sent.
func ShardSender(address *micro.ServiceAddress) Sender {
	assert.That(address != nil, "shard sender has nil address")
	return Sender{id: micro.String(address), shard: true}
}

// ID returns the player ID, or the sending shard's address ("project.shard").
// Use it when any sender will do, such as in logs.
func (s Sender) ID() string { return s.id }

// Player returns the player ID and true when a player sent the command.
func (s Sender) Player() (string, bool) {
	if s.shard {
		return "", false
	}

	return s.id, s.id != ""
}

// Shard returns the sending shard's address and true when another shard sent the command.
func (s Sender) Shard() (string, bool) {
	if !s.shard {
		return "", false
	}

	return s.id, true
}

// Payload is the interface all command payloads must implement.
type Payload interface {
	schema.Serializable
}

// Idempotent makes a command retry-safe. Embed it in any command struct (sync.Target embeds it
// automatically). Cardinal judges each nonzero CommandID a player sends once and remembers the
// verdict for 30 s of server time, at most 256 IDs per player, oldest dropped first. A repeat
// never reaches a handler: a repeat of an admitted command is dropped, and a repeat of a rejected
// one is rejected again, so a client may send the same payload again until it hears back. 0 means
// no ID: every copy is judged. The memory is not persisted across shard restarts.
type Idempotent struct {
	CommandID uint64
}

// SyncCommandID returns the command's ID, or 0 if it has none.
func (i Idempotent) SyncCommandID() uint64 { return i.CommandID }

// ID is a unique identifier for a command type, used for bookkeeping and performance boosts.
type ID = uint32

// MaxID is the maximum number of command types that can be registered.
const MaxID = math.MaxUint32 - 1

// InvalidID is a sentinel id for errors or when we have exceeded the maximum command count.
const InvalidID = MaxID + 1

// initialCommandBufferCapacity is the starting capacity of command buffers.
const initialCommandBufferCapacity = 128

// Manager manages command registration and stores commands received to be passed to the ECS world.
// Command IDs are mainly used for quick lookup: World.Commands resolves a name to an ID once and
// indexes the read-only buffer directly.
type Manager struct {
	nextID   ID             // Next available command ID
	catalog  map[string]ID  // Command name -> command ID
	types    []reflect.Type // payload type, indexed by command ID
	queues   []Queue        // queue for incoming commands, indexed by command ID
	commands [][]Command    // read-only commands slice used by ECS systems, indexed by command ID
}

// NewManager creates a new command manager.
func NewManager() Manager {
	// We don't have to preallocate the slices as allocations only happen during command registration,
	// which happens before we start accepting requests and run systems.
	return Manager{
		nextID:   0,
		catalog:  make(map[string]ID),
		types:    make([]reflect.Type, 0),
		queues:   make([]Queue, 0),
		commands: make([][]Command, 0),
	}
}

// Register registers queue's payload type under name. Registering the same type again returns its
// existing ID. Reusing a name for another type returns an error.
func (m *Manager) Register(name string, queue Queue) (ID, error) {
	if name == "" {
		return 0, eris.New("command name cannot be empty")
	}

	typ := reflect.TypeOf(queue.Zero())
	if id, exists := m.catalog[name]; exists {
		if m.types[id] != typ {
			return 0, eris.Errorf(
				"command %s already registered with a different type: %v, not %v", name, m.types[id], typ)
		}

		return id, nil
	}

	if m.nextID > MaxID {
		return 0, eris.New("max number of commands exceeded")
	}

	id := m.nextID
	m.catalog[name] = id
	m.types = append(m.types, typ)
	m.commands = append(m.commands, make([]Command, 0, initialCommandBufferCapacity))
	m.queues = append(m.queues, queue)

	m.nextID++
	assert.That(int(m.nextID) == len(m.commands), "command id doesn't match number of commands")

	return id, nil
}

// Enqueue stores a command in its corresponding queue. The queues map isn't lock protected, and it
// is expected that there exists only 1 caller for each command type, therefore each caller reads
// a different key. This is ok because concurrent reads on Go maps are allowed.
func (m *Manager) Enqueue(ctx context.Context, command *iscv1.Command, sender Sender) error {
	// Enqueue expects callers to validate the command, so here we just assert for defense in depth.
	// NOTE: one extra assertion that we can't put here is if command.address == this shard.address.
	// The caller must be responsible for checking this.
	assert.That(command.GetName() != "", "command has empty name")
	assert.That(command.GetAddress() != nil, "command has nil address")
	assert.That(sender.id != "", "command has no sender")
	// Payload may be empty: a command whose proto message has no set fields serializes to zero
	// bytes (e.g. lobby_heartbeat). Identity lives in name/address/sender, so an empty payload
	// is valid — only those three are real invariants.

	// We're doing 2 lookups here to keep the Enqueue caller simple, at the cost of less performance.
	// If this is determined to be a bottleneck in the future, do what callers of Get do and store the
	// ID of the command in the caller, so we can do a direct index with Enqueue(id, command).
	name := command.GetName()

	id, exists := m.catalog[name]
	if !exists {
		return eris.Errorf("unregistered command: %s", name)
	}

	return m.queues[id].Enqueue(ctx, command, sender)
}

// Get retrieves a slice of commands given the command ID. The ID is returned from Register, and
// callers are expected to store it for calls to Get. This API is used vs using the command's name
// as the index as that requires an extra map lookup. We sacrifice extra complexity at the caller
// to make sure lookups are fast as Get is a hot path as it is called every tick.
func (m *Manager) Get(id ID) ([]Command, error) {
	if id >= m.nextID {
		return nil, eris.Errorf("unregistered command id: %d", id)
	}

	return m.commands[id], nil
}

// Lookup returns the ID registered for T. It fails when T's name is unregistered or registered to
// another type, so a caller never reads another type's commands as T.
func (m *Manager) Lookup[T Payload]() (ID, error) {
	var zero T

	id, exists := m.catalog[zero.Name()]
	if !exists {
		return 0, eris.Errorf("command %s is not registered; call RegisterCommand before StartGame", zero.Name())
	}

	if m.types[id] != reflect.TypeFor[T]() {
		return 0, eris.Errorf("command %s is registered as %v, not %T", zero.Name(), m.types[id], zero)
	}

	return id, nil
}

// Drain collects commands from the queues to read-only command buffers. It also returns a list of
// all commands collected thus far (used by the transaction log). Drain is expected to be called at
// the start of each tick.
func (m *Manager) Drain() []Command {
	// Clear buffers from previous tick to reuse the slices. Zero them first so the backing arrays
	// don't keep processed payloads reachable.
	for id := range m.commands {
		clear(m.commands[id])
		m.commands[id] = m.commands[id][:0]
	}

	all := make([]Command, 0, len(m.commands)*initialCommandBufferCapacity)
	for id, queue := range m.queues {
		queue.Drain(&m.commands[id])
		all = append(all, m.commands[id]...)
	}

	return all
}

// Retain keeps, in order, only the drained commands for which keep returns true. Call it after
// Drain and before systems read the buffers.
func (m *Manager) Retain(keep func(Command) bool) {
	for id := range m.commands {
		m.commands[id] = slices.DeleteFunc(m.commands[id], func(cmd Command) bool { return !keep(cmd) })
	}
}

// Clear discards all pending commands from both queues and buffers.
func (m *Manager) Clear() {
	for id := range m.queues {
		m.queues[id].Drain(&m.commands[id])
		clear(m.commands[id])
		m.commands[id] = m.commands[id][:0]
	}
}

// -------------------------------------------------------------------------------------------------
// Test helpers
// -------------------------------------------------------------------------------------------------

// Names returns the names of all registered command types, sorted so a seeded fuzzer that draws
// from them replays.
func (m *Manager) Names() []string {
	return slices.Sorted(maps.Keys(m.catalog))
}

// Zero returns a zero-value instance of the named command's payload type.
func (m *Manager) Zero(name string) Payload {
	id, exists := m.catalog[name]
	assert.That(exists, "command doesn't exist")

	return m.queues[id].Zero()
}
