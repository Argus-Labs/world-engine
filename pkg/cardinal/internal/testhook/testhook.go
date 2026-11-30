// Package testhook is the narrow seam between package cardinal and package cardinaltest. Package
// cardinal registers its Hooks at load time; cardinaltest drives worlds through them. Keeping the
// harness behind this seam keeps the testing package, test utilities and the NATS test server out
// of production binaries without exporting engine internals from cardinal.
package testhook

import (
	"context"
	"io"
	"reflect"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	microv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/micro/v1"
)

// Event is a client-facing event a step dispatched.
type Event struct {
	Recipient string // "" for Broadcast
	Name      string
	Data      []byte // MessagePack, as sent on the wire
	Payload   any    // Data decoded into a fresh value of the registered type
}

// ShardCommand is a command a step sent to another shard.
type ShardCommand struct {
	Project string
	ShardID string
	Address string // Canonical address string, for digests
	Name    string
	Data    []byte
	Payload any
}

// SystemEvent is a system event a step's systems emitted.
type SystemEvent struct {
	Name    string
	Payload any // The value as emitted; encoded only when a digest needs it
}

// Recorder collects one step's outputs. Package cardinal appends to it; cardinaltest reads it.
type Recorder struct {
	Events        []Event
	ShardCommands []ShardCommand
	Emitted       []SystemEvent
}

// Reset clears the recorded outputs before a step.
func (r *Recorder) Reset() {
	r.Events, r.ShardCommands, r.Emitted = nil, nil, nil
}

// Sender identifies who sent an injected command: a player, or a shard when ShardID is set.
type Sender struct {
	Player  string
	Project string
	ShardID string
}

// DSTOptions configures a world for deterministic simulation testing.
type DSTOptions struct {
	SnapshotRate uint32
	Storage      snapshot.Storage
	// OnBadOutput is called (on the tick goroutine) when a dispatched event or shard command is
	// malformed.
	OnBadOutput func(msg string)
}

// E2EOptions configures a world for an end-to-end run against a real NATS server.
type E2EOptions struct {
	NATSURL     string
	ConnectAddr string
	OnBadOutput func(msg string)
}

// E2EWorld is a world StartE2E started.
type E2EWorld struct {
	// Shutdown stops the ConnectRPC service.
	Shutdown func(context.Context) error
	// LiveEntities returns the live entity IDs as of the end of the latest tick. Safe to call from
	// any goroutine while the world runs; nil before the first tick.
	LiveEntities func() []uint64
}

// Hooks is the engine surface cardinaltest uses. W is *cardinal.World and S is cardinal.System.
type Hooks[W, S any] struct {
	// NewTestWorld builds an initialized world on a test clock with alias checking on, recording
	// every step's outputs into rec. Logs go to log.
	NewTestWorld func(log io.Writer, setup func(W), rec *Recorder) (W, error)
	// RunSystem, RunFunc and Tick run one step at the test clock, recording into rec.
	RunSystem func(w W, rec *Recorder, s S)
	RunFunc   func(w W, rec *Recorder, fn func(W))
	Tick      func(w W, rec *Recorder)
	// SendCommand encodes cmd and queues it from sender for the next tick.
	SendCommand func(w W, sender Sender, cmd any) error
	// SendSystemEvent queues an intra-tick system event before the next step.
	SendSystemEvent func(w W, evt any) error
	// StateBytes encodes the world state as a snapshot would.
	StateBytes func(w W) []byte

	// NewDSTWorld builds an initialized world for DST with in-memory snapshot storage.
	NewDSTWorld func(opts DSTOptions, setup func(W)) (W, error)
	// CommandTypes returns the registered command names in sorted order and their payload types.
	CommandTypes func(w W) ([]string, map[string]reflect.Type)
	// SendEncodedCommand queues an already-encoded command payload from player.
	SendEncodedCommand func(w W, name string, payload []byte, player string) error
	// Encode encodes a payload as the engine does.
	Encode func(v any) ([]byte, error)
	// Check verifies structural ECS invariants and that no components share mutable references.
	Check func(w W) error
	// CheckStructure verifies structural ECS invariants only.
	CheckStructure func(w W) error
	// TickAt runs one production tick at timestamp.
	TickAt func(w W, timestamp time.Time)
	// Restart resets the world as a crash restart does; RestoreLatest then loads the latest
	// snapshot from storage.
	Restart       func(w W)
	RestoreLatest func(w W) error
	// State returns the world state as a snapshot proto; CopyState loads src's state and tick
	// into dst.
	State     func(w W) (*cardinalv1.WorldState, error)
	CopyState func(dst, src W) error

	// StartE2E rewires a world built by the game's own setup to use the test NATS server and dev
	// auth, and starts its ConnectRPC service. Run starts the run loop.
	StartE2E func(w W, opts E2EOptions) (E2EWorld, error)
	Run      func(ctx context.Context, w W) error
	// Address returns the world's own service address, which client commands must name.
	Address func(w W) *microv1.ServiceAddress
	// DevPlayerHeader is the request header that names the player under dev auth.
	DevPlayerHeader string
}

//nolint:gochecknoglobals // Set once at package cardinal load; read-only afterwards.
var registered any

// Register records package cardinal's hooks. It returns struct{} so it can run in a package-level
// var initializer.
func Register[W, S any](h Hooks[W, S]) struct{} {
	registered = h

	return struct{}{}
}

// Get returns the registered hooks. It panics if package cardinal is not linked or W and S do not
// match the registered types.
func Get[W, S any]() Hooks[W, S] {
	h, ok := registered.(Hooks[W, S])
	if !ok {
		panic("testhook: package cardinal has not registered its hooks")
	}

	return h
}
