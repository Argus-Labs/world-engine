package server_test

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/sync/synctest"
	"github.com/argus-labs/world-engine/world/wire"
)

// debugClient returns a client of a host's debug service, on its management listener, and the
// function that closes its connections. For a host that serves no management listener it is a
// client of the session listener.
func debugClient(r *running, opts ...connect.ClientOption) (worldv3connect.DebugServiceClient, func()) {
	httpClient, closeIdle := session.NewH2CClient()

	url := r.url
	if addr := r.host.ManagementAddr(); addr != nil {
		url = "http://" + addr.String()
	}

	return worldv3connect.NewDebugServiceClient(httpClient, url, opts...), closeIdle
}

func request[T any](msg *T) *connect.Request[T] { return connect.NewRequest(msg) }

// state asks the debug service for the shard's state.
func state(
	t *testing.T, debug worldv3connect.DebugServiceClient, req *worldv3.GetStateRequest,
) *worldv3.GetStateResponse {
	t.Helper()

	resp, err := debug.GetState(t.Context(), request(req))
	require.NoError(t, err)

	return resp.Msg
}

// heroHealth reads a hero's health from a state response.
func heroHealth(t *testing.T, catalog *wire.Catalog, got *worldv3.GetStateResponse, entity uint64) Health {
	t.Helper()

	codec, err := wire.CodecFor[Health](catalog)
	require.NoError(t, err)

	for _, table := range got.GetTables() {
		if table.GetName() != "combat.Health" {
			continue
		}

		for _, row := range table.GetRows() {
			if row.GetEntity() == entity {
				var health Health
				require.NoError(t, codec.Decode(row.GetPayload(), &health))

				return health
			}
		}
	}

	require.FailNow(t, "the state has no health for the entity")

	return Health{}
}

// TestDebugReportsPerWorldScope verifies Introspect exposes PerWorld for per-world vars.
func TestDebugReportsPerWorldScope(t *testing.T) {
	t.Parallel()

	factory := game(0, withPerWorld)
	opts := options(t, t.TempDir(), factory)
	opts.Debug = true

	debug, closeDebug := debugClient(serve(t, opts, factory))
	defer closeDebug()

	info, err := debug.Introspect(t.Context(), request(&worldv3.IntrospectRequest{}))
	require.NoError(t, err)

	scopes := make(map[string]bool)
	for _, typ := range info.Msg.GetTypes() {
		scopes[typ.GetName()] = typ.GetPerWorld()
	}

	require.Contains(t, scopes, "mailer.MailLog")
	assert.True(t, scopes["mailer.MailLog"])
	require.Contains(t, scopes, "combat.DebugFlags")
	assert.False(t, scopes["combat.DebugFlags"])
}

// TestDebugService drives a shard through the v3 debug service: Introspect, Pause/Resume/Step/Reset
// preconditions, GetState (entities, tables, singletons, timers, outboxes with Epoch), and live
// session mirroring across pause/step/resume/reset.
func TestDebugService(t *testing.T) {
	t.Parallel()

	const players = 2

	factory := game(players, withSignals, withTimers, withMailer)
	ticker := &recordingLink{}

	opts := options(t, t.TempDir(), factory)
	opts.Debug = true
	opts.Links = []server.Link{ticker}

	r := serve(t, opts, factory)
	catalog := r.host.Catalog()

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	ctx := t.Context()

	p := newPlayer(t, 0, r.url, catalog)
	l, err := p.open(nil)
	require.NoError(t, err)

	t.Cleanup(p.closeIdle)

	require.Eventually(t, func() bool { return l.tick() >= 10 }, 30*time.Second, time.Millisecond)

	// Introspect: what the shard is.
	info, err := debug.Introspect(ctx, request(&worldv3.IntrospectRequest{}))
	require.NoError(t, err)

	hash := catalog.SchemaHash()

	assert.Equal(t, uint32(testTickRate), info.Msg.GetTickRate())
	assert.Equal(t, catalog.Epoch(), info.Msg.GetProtocolEpoch())
	assert.Equal(t, hash[:], info.Msg.GetSchemaHash())
	assert.Equal(t, opts.Lock, info.Msg.GetLock())
	assert.Equal(t, r.host.StreamEpoch(), info.Msg.GetStreamEpoch())

	sim, err := world.New(factory)
	require.NoError(t, err)

	defer func() { _ = sim.Close() }()

	require.Len(t, info.Msg.GetTypes(), len(sim.Schema()))

	var prevID uint32
	for _, typ := range info.Msg.GetTypes() {
		assert.GreaterOrEqual(t, typ.GetTypeId(), prevID, "types must be in ascending type_id order")
		prevID = typ.GetTypeId()

		entry, ok := catalog.ByName(typ.GetName())
		require.True(t, ok, typ.GetName())
		assert.Equal(t, entry.ID, typ.GetTypeId(), typ.GetName())

		switch typ.GetName() {
		case "combat.Health":
			assert.Equal(t, "table", typ.GetKind())
			assert.Equal(t, "public", typ.GetVisibility())
		case "combat.AttackPlayerCommand":
			assert.Equal(t, "command", typ.GetKind())
			assert.Equal(t, []string{"players"}, typ.GetSenders())
		case "combat.Pulse":
			assert.Equal(t, "input", typ.GetKind())
			assert.Equal(t, []string{"host"}, typ.GetSenders())
		case "mailer.MailLog":
			assert.Equal(t, "var", typ.GetKind())
			assert.True(t, typ.GetPerWorld())
		}
	}

	// Preconditions while running: Step, Resume, and Reset require a paused shard.
	_, err = debug.Step(ctx, request(&worldv3.StepRequest{Ticks: 1}))
	requireCode(t, connect.CodeFailedPrecondition, err)

	_, err = debug.Resume(ctx, request(&worldv3.ResumeRequest{}))
	requireCode(t, connect.CodeFailedPrecondition, err)

	_, err = debug.Reset(ctx, request(&worldv3.ResetRequest{}))
	requireCode(t, connect.CodeFailedPrecondition, err)

	// Pause: the shard stops at a boundary, and stays there. A second Pause fails precondition.
	paused, err := debug.Pause(ctx, request(&worldv3.PauseRequest{}))
	require.NoError(t, err)

	_, err = debug.Pause(ctx, request(&worldv3.PauseRequest{}))
	requireCode(t, connect.CodeFailedPrecondition, err)

	at := world.TickNum(paused.Msg.GetTickHeight())
	require.GreaterOrEqual(t, at, world.TickNum(10))
	require.Eventually(t, func() bool { return l.tick() == at }, 30*time.Second, time.Millisecond)

	// Many tick intervals pass, and no tick runs.
	time.Sleep(50 * time.Millisecond)

	got := state(t, debug, &worldv3.GetStateRequest{})
	assert.True(t, got.GetIsPaused())
	assert.Equal(t, uint64(at), got.GetTickHeight())
	assert.Equal(t, at, ticker.committed())
	assert.Equal(t, at, l.tick())
	assert.True(t, l.open())

	// Timers and Outboxes (with Epoch == StreamEpoch) are populated in GetState.
	require.Len(t, got.GetTimers(), 1)
	assert.Equal(t, "combat.Ping", got.GetTimers()[0].GetName())
	require.Len(t, got.GetTimers()[0].GetItems(), 1)
	assert.Contains(t, got.GetTimers()[0].GetItems()[0].GetJson(), "heartbeat")

	require.Len(t, got.GetOutboxes(), 1)
	assert.Equal(t, "mailer.Letter", got.GetOutboxes()[0].GetName())
	require.NotEmpty(t, got.GetOutboxes()[0].GetMessages())
	assert.Equal(t, r.host.StreamEpoch(), got.GetOutboxes()[0].GetMessages()[0].GetEpoch())
	assert.Equal(t, "test.far", got.GetOutboxes()[0].GetMessages()[0].GetTo())

	// A session that opens while the shard is paused is given its baseline all the same.
	late := newPlayer(t, 1, r.url, catalog)
	lateStream, err := late.open(nil)
	require.NoError(t, err)

	t.Cleanup(late.closeIdle)

	require.Eventually(t, func() bool { return lateStream.tick() == at }, 30*time.Second, time.Millisecond)

	// Read the state: every entity, every table, each value in its wire bytes and as JSON.
	require.Len(t, got.GetEntities(), players)

	hero := got.GetEntities()[0]
	assert.Equal(t, string(playerIdentity(0)), hero.GetOwner())
	assert.Zero(t, hero.GetParent())

	before := heroHealth(t, catalog, got, hero.GetId())
	assert.Equal(t, int64(heroHP), before.HP)

	var rendered struct {
		HP    string
		MaxHP string
	}

	for _, table := range got.GetTables() {
		if table.GetName() == "combat.Health" {
			require.Len(t, table.GetRows(), players)
			require.NoError(t, json.Unmarshal([]byte(table.GetRows()[0].GetJson()), &rendered))
		}
	}

	assert.Equal(t, strconv.Itoa(heroHP), rendered.HP, "a 64-bit integer is a decimal string in the JSON")

	// What the state says of the public tables is what the session's mirror holds.
	assert.Positive(t, requireMirrorHolds(t, got, l.held()))

	// A selection, without the JSON and the entities.
	some := state(t, debug, &worldv3.GetStateRequest{
		Types: []string{"combat.Health", "combat.DebugFlags"}, OmitJson: true, OmitEntities: true,
	})
	require.Len(t, some.GetTables(), 1)
	require.Len(t, some.GetSingletons(), 1)
	assert.Empty(t, some.GetEntities())
	assert.Empty(t, some.GetTimers())
	assert.Empty(t, some.GetOutboxes())
	assert.Empty(t, some.GetTables()[0].GetRows()[0].GetJson())
	assert.NotEmpty(t, some.GetTables()[0].GetRows()[0].GetPayload())
	assert.Equal(t, "combat.DebugFlags", some.GetSingletons()[0].GetName())

	// Step: a command sent to a paused shard waits, and runs in the first tick that is stepped.
	p.hit(l)
	require.Eventually(t, func() bool { return r.host.SessionStats().Admitted == 1 }, 30*time.Second, time.Millisecond)

	stepped, err := debug.Step(ctx, request(&worldv3.StepRequest{Ticks: 1}))
	require.NoError(t, err)
	require.Equal(t, uint64(at+1), stepped.Msg.GetTickHeight())
	require.Eventually(t, func() bool { return p.answers(1) == 1 }, 30*time.Second, time.Millisecond)

	after := heroHealth(t, catalog, state(t, debug, &worldv3.GetStateRequest{}), hero.GetId())
	assert.Equal(t, before.HP-1, after.HP, "the hit landed in the stepped tick")

	// Step N: exactly N ticks, and the shard is paused again.
	stepped, err = debug.Step(ctx, request(&worldv3.StepRequest{Ticks: 7}))
	require.NoError(t, err)
	require.Equal(t, uint64(at+8), stepped.Msg.GetTickHeight())
	require.Eventually(t, func() bool { return l.tick() == at+8 && lateStream.tick() == at+8 },
		30*time.Second, time.Millisecond)

	time.Sleep(50 * time.Millisecond)

	got = state(t, debug, &worldv3.GetStateRequest{OmitJson: true})
	assert.True(t, got.GetIsPaused())
	assert.Equal(t, uint64(at+8), got.GetTickHeight())
	assert.Equal(t, at+8, ticker.committed())

	// A step has a bound.
	_, err = debug.Step(ctx, request(&worldv3.StepRequest{Ticks: 1_000_000}))
	requireCode(t, connect.CodeInvalidArgument, err)

	// Reset while paused: takes effect on the next two ticks (reset tick + re-Init tick).
	_, err = debug.Reset(ctx, request(&worldv3.ResetRequest{}))
	require.NoError(t, err)

	stepped, err = debug.Step(ctx, request(&worldv3.StepRequest{Ticks: 2}))
	require.NoError(t, err)

	at = world.TickNum(stepped.Msg.GetTickHeight())

	now := state(t, debug, &worldv3.GetStateRequest{})
	require.Len(t, now.GetEntities(), players)
	assert.Equal(t, int64(heroHP), heroHealth(t, catalog, now, now.GetEntities()[0].GetId()).HP,
		"the hero has full HP back after Reset + 2 stepped ticks")

	// The session followed the reset: its mirror matches the shard.
	require.Eventually(t, func() bool { return l.tick() == at }, 30*time.Second, time.Millisecond)
	assert.Positive(t, requireMirrorHolds(t, now, l.held()))

	// Resume: the loop runs again, on the same sessions, which missed nothing.
	_, err = debug.Resume(ctx, request(&worldv3.ResumeRequest{}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return l.tick() >= at+40 }, 30*time.Second, time.Millisecond)

	got = state(t, debug, &worldv3.GetStateRequest{OmitJson: true, OmitEntities: true})
	assert.False(t, got.GetIsPaused())
	assert.True(t, l.open())
	assert.True(t, lateStream.open())

	l.mu.Lock()
	assert.Zero(t, l.mirror.Gaps(), "the session got a frame for every tick, paused or not")
	l.mu.Unlock()

	require.NoError(t, r.stop())
}

// TestPauseAndStepMakeTheLastTickDurable: Pause and Step submit a snapshot for the paused tick if
// not yet submitted so links see durability advance immediately even while the shard is paused.
func TestPauseAndStepMakeTheLastTickDurable(t *testing.T) {
	t.Parallel()

	factory := game(1, withSignals, withSlowTick(5*time.Millisecond))
	ticker := &recordingLink{}

	opts := options(t, t.TempDir(), factory)
	opts.Debug = true
	opts.SnapshotRate = 0 // No periodic snapshots: only Pause and Step make ticks durable.
	opts.Links = []server.Link{ticker}
	opts.TickRate = world.DefaultTickRate

	r := serve(t, opts, factory)

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	ctx := t.Context()

	require.Eventually(t, func() bool { return ticker.committed() >= 5 }, 30*time.Second, time.Millisecond)

	paused, err := debug.Pause(ctx, request(&worldv3.PauseRequest{}))
	require.NoError(t, err)

	at := world.TickNum(paused.Msg.GetTickHeight())

	require.Eventually(t, func() bool { return ticker.toldDurable() == at }, 30*time.Second, time.Millisecond,
		"paused at tick %d, and the link was not told the tick is durable", at)

	stepped, err := debug.Step(ctx, request(&worldv3.StepRequest{Ticks: 1}))
	require.NoError(t, err)

	at = world.TickNum(stepped.Msg.GetTickHeight())

	require.Eventually(t, func() bool { return ticker.toldDurable() == at }, 30*time.Second, time.Millisecond,
		"stepped to tick %d, and the link was not told the tick is durable", at)

	require.NoError(t, r.stop())
}

// requireMirrorHolds checks that every public row of a state response is in what a mirror holds,
// byte for byte, and returns how many rows that was.
func requireMirrorHolds(t *testing.T, got *worldv3.GetStateResponse, held synctest.State) int {
	t.Helper()

	public := 0

	for _, table := range got.GetTables() {
		if table.GetVisibility() != "public" {
			continue
		}

		for _, row := range table.GetRows() {
			key := synctest.Key{Type: table.GetTypeId(), Entity: world.Entity(row.GetEntity())}
			require.Equal(t, held.Rows[key], row.GetPayload(), "%s of entity %d", table.GetName(), row.GetEntity())

			public++
		}
	}

	return public
}

// TestDebugServiceIsOptIn: a host without Options.Debug does not serve the debug service; with
// Options.Debug it serves Pause and Reset directly without needing a separate debug module.
func TestDebugServiceIsOptIn(t *testing.T) {
	t.Parallel()

	factory := game(1)

	closed := serve(t, options(t, t.TempDir(), factory), factory)
	debug, closeDebug := debugClient(closed)

	defer closeDebug()

	_, err := debug.Pause(t.Context(), request(&worldv3.PauseRequest{}))
	requireCode(t, connect.CodeUnimplemented, err)

	opts := options(t, t.TempDir(), factory)
	opts.Debug = true

	open := serve(t, opts, factory)
	debug, closeOpen := debugClient(open)

	defer closeOpen()

	_, err = debug.Pause(t.Context(), request(&worldv3.PauseRequest{}))
	require.NoError(t, err)

	_, err = debug.Reset(t.Context(), request(&worldv3.ResetRequest{}))
	require.NoError(t, err)
}

// TestDebugServiceRefusesOversizedRequests: requests larger than session.DefaultMaxMessageBytes
// are refused with CodeResourceExhausted before decoding.
func TestDebugServiceRefusesOversizedRequests(t *testing.T) {
	t.Parallel()

	factory := game(1)
	opts := options(t, t.TempDir(), factory)
	opts.Debug = true

	r := serve(t, opts, factory)
	debug, closeDebug := debugClient(r)

	defer closeDebug()

	_, err := debug.GetState(t.Context(), request(&worldv3.GetStateRequest{
		Types: []string{strings.Repeat("x", session.DefaultMaxMessageBytes)},
	}))
	requireCode(t, connect.CodeResourceExhausted, err)

	_, err = debug.GetState(t.Context(), request(&worldv3.GetStateRequest{OmitJson: true}))
	require.NoError(t, err)
}

// TestStepCancelsPromptlyOnShutdownAndRPCCancel: a large Step checks both the RPC context and
// the server's shutdown signal between ticks so SIGTERM or caller cancellation aborts promptly.
func TestStepCancelsPromptlyOnShutdownAndRPCCancel(t *testing.T) {
	t.Parallel()

	t.Run("rpc cancel", func(t *testing.T) {
		t.Parallel()

		var ran atomic.Int32

		factory := game(1, withSlowTick(2*time.Millisecond), func(c *gameConfig) { c.ran = &ran })
		opts := options(t, t.TempDir(), factory)
		opts.Debug = true

		r := boot(t, opts, factory)
		r.host.StartPaused()
		r.start()

		debug, closeDebug := debugClient(r)
		defer closeDebug()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stepErr := make(chan error, 1)

		go func() {
			_, err := debug.Step(ctx, request(&worldv3.StepRequest{Ticks: 10_000}))
			stepErr <- err
		}()

		require.Eventually(t, func() bool { return ran.Load() >= 3 }, 5*time.Second, time.Millisecond)

		start := time.Now()

		cancel()

		requireCode(t, connect.CodeCanceled, <-stepErr)

		// Follow-up GetState through d.between proves the server-side Step loop itself aborted.
		got, err := debug.GetState(t.Context(), request(&worldv3.GetStateRequest{OmitJson: true}))
		require.NoError(t, err)
		assert.True(t, got.Msg.GetIsPaused())
		assert.Less(t, time.Since(start), 5*time.Second)
		assert.Less(t, ran.Load(), int32(10_000))
	})

	t.Run("server shutdown", func(t *testing.T) {
		t.Parallel()

		var ran atomic.Int32

		factory := game(1, withSlowTick(2*time.Millisecond), func(c *gameConfig) { c.ran = &ran })
		opts := options(t, t.TempDir(), factory)
		opts.Debug = true

		r := boot(t, opts, factory)
		r.host.StartPaused()
		r.start()

		debug, closeDebug := debugClient(r)
		defer closeDebug()

		stepErr := make(chan error, 1)

		go func() {
			_, err := debug.Step(t.Context(), request(&worldv3.StepRequest{Ticks: 10_000}))
			stepErr <- err
		}()

		require.Eventually(t, func() bool { return ran.Load() >= 3 }, 5*time.Second, time.Millisecond)

		start := time.Now()

		require.NoError(t, r.stop())
		assert.Less(t, time.Since(start), 5*time.Second, "shutdown must interrupt a long Step promptly")

		err := <-stepErr
		require.Error(t, err)
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	})
}
