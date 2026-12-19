// Package worldtest provides an in-memory simulation harness for testing Slim v4 games.
//
// By default every harness enables [world.World.EnableAliasingAudit], failing a test immediately
// if gameplay mutates a slice or map obtained through Get without calling Set or Mut.
package worldtest

import (
	"bytes"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
)

// Harness drives one in-memory [world.World] in tests.
type Harness[G world.Game] struct {
	t       testing.TB
	factory func(reg *world.Registry) G
	opts    world.Options
	w       *world.World
	game    G
	now     time.Time

	pending []world.InputItem
	seqByID map[world.Identity]uint64
	last    world.TickResult
}

// New constructs a test harness for factory with aliasing auditing enabled by default.
func New[G world.Game](t testing.TB, factory func(reg *world.Registry) G, opts ...world.Options) *Harness[G] {
	t.Helper()

	var opt world.Options
	if len(opts) > 0 {
		opt = opts[0]
	}

	h := &Harness[G]{
		t:       t,
		factory: factory,
		now:     time.Unix(1_700_000_000, 0).UTC(),
		seqByID: make(map[world.Identity]uint64),
	}

	if opt.Now == nil {
		opt.Now = func() time.Time { return h.now }
	}

	h.opts = opt

	w, err := world.New(world.MakeFactory(factory), opt)
	require.NoError(t, err)
	w.EnableAliasingAudit()

	h.w = w
	h.game, _ = w.Game().(G)

	t.Cleanup(func() {
		_ = h.w.Close()
	})

	return h
}

// World returns the underlying [world.World].
func (h *Harness[G]) World() *world.World { return h.w }

// Game returns the typed root game instance.
func (h *Harness[G]) Game() G { return h.game }

// Player returns a test player [world.Identity].
func (h *Harness[G]) Player(name string) world.Identity { return world.Identity(name) }

// SetWallTime sets the harness's deterministic wall clock (returned by ctx.WallTime()).
func (h *Harness[G]) SetWallTime(tm time.Time) { h.now = tm }

// Send queues a player command for the next [Harness.Tick].
func (h *Harness[G]) Send(sender world.Identity, body any) {
	h.seqByID[sender]++
	h.pending = append(h.pending, world.InputItem{
		Sender: sender,
		Seq:    h.seqByID[sender],
		Body:   body,
	})
}

// Inject queues an unconditional host/platform input for the next [Harness.Tick].
func (h *Harness[G]) Inject(body any) {
	h.pending = append(h.pending, world.InputItem{
		Sender: world.HostIdentity,
		Body:   body,
		Host:   true,
	})
}

// Do executes fn in a writable context outside a tick.
func (h *Harness[G]) Do(fn func(ctx *world.Context)) {
	h.t.Helper()
	h.w.Do(fn)
}

// Tick advances the world by one tick, asserting no aliasing violation occurred, and returns the
// [world.TickResult].
func (h *Harness[G]) Tick() world.TickResult {
	h.t.Helper()

	res, err := h.TickErr()
	require.NoError(h.t, err)

	return res
}

// TickErr advances the world by one tick and returns any error (including [world.ErrAliasedMutation]).
func (h *Harness[G]) TickErr() (world.TickResult, error) {
	h.t.Helper()

	inputs := h.pending
	h.pending = nil
	h.now = h.now.Add(h.w.Interval())

	res, err := h.w.Tick(inputs...)
	h.last = res

	return res, err
}

// TickN advances the world by n ticks.
func (h *Harness[G]) TickN(n int) {
	h.t.Helper()

	for range n {
		h.Tick()
	}
}

// LastResult returns the [world.TickResult] from the most recent tick.
func (h *Harness[G]) LastResult() world.TickResult { return h.last }

// Replies returns the command replies from the most recent tick.
func (h *Harness[G]) Replies() []world.Reply { return h.last.Replies }

// Events decodes all emitted events of type T from the most recent tick, in emission order.
func Events[T any, G world.Game](h *Harness[G], ev world.Event[T]) []T {
	h.t.Helper()

	coder, err := msgpack.CompileTyped[T]()
	require.NoError(h.t, err)

	tid := ev.TypeID()

	var out []T

	for _, emitted := range h.last.Events {
		if emitted.TypeID != tid {
			continue
		}

		var val T
		require.NoError(h.t, coder.Decode(emitted.Payload, unsafe.Pointer(&val)))

		out = append(out, val)
	}

	return out
}

// SnapshotAndRestore encodes engine state plus optional [world.Snapshotter] state into memory,
// builds a fresh world from the same factory, restores into it, and returns the new harness.
func (h *Harness[G]) SnapshotAndRestore() *Harness[G] {
	h.t.Helper()

	var engBuf, userBuf bytes.Buffer
	require.NoError(h.t, h.w.EncodeEngineState(&engBuf))

	if snap, ok := h.w.Game().(world.Snapshotter); ok {
		require.NoError(h.t, snap.Snapshot(&userBuf))
	}

	next := New(h.t, h.factory, h.opts)
	next.now = h.now

	var userRestore func() error

	if snap, ok := next.w.Game().(world.Snapshotter); ok {
		data := userBuf.Bytes()
		userRestore = func() error {
			return snap.Restore(bytes.NewReader(data))
		}
	}

	require.NoError(h.t, next.w.DecodeEngineState(engBuf.Bytes(), userRestore))

	return next
}

// EngineBytes returns the canonical engine snapshot bytes (for restore-equivalence assertions).
func (h *Harness[G]) EngineBytes() []byte {
	h.t.Helper()

	var buf bytes.Buffer
	require.NoError(h.t, h.w.EncodeEngineState(&buf))

	return buf.Bytes()
}
