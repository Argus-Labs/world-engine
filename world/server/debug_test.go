package server_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/tests/fixtures/combat"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/sync/synctest"
	"github.com/argus-labs/world-engine/world/wire"
)

// debugClient returns a client of a host's debug service, on its management listener, and the
// function that closes its connections. For a host that serves no management listener it is a
// client of the session listener.
func debugClient(r *running, opts ...connect.ClientOption) (worldv2connect.DebugServiceClient, func()) {
	httpClient, closeIdle := session.NewH2CClient()

	url := r.url
	if addr := r.host.ManagementAddr(); addr != nil {
		url = "http://" + addr.String()
	}

	return worldv2connect.NewDebugServiceClient(httpClient, url, opts...), closeIdle
}

func request[T any](msg *T) *connect.Request[T] { return connect.NewRequest(msg) }

// state asks the debug service for the shard's state.
func state(
	t *testing.T, debug worldv2connect.DebugServiceClient, req *worldv2.GetStateRequest,
) *worldv2.GetStateResponse {
	t.Helper()

	resp, err := debug.GetState(t.Context(), request(req))
	require.NoError(t, err)

	return resp.Msg
}

// heroHealth reads a hero's health from a state response.
func heroHealth(t *testing.T, catalog *wire.Catalog, got *worldv2.GetStateResponse, entity uint64) combat.Health {
	t.Helper()

	codec, err := wire.CodecFor[combat.Health](catalog)
	require.NoError(t, err)

	for _, table := range got.GetTables() {
		if table.GetName() != "combat.Health" {
			continue
		}

		for _, row := range table.GetRows() {
			if row.GetEntity() == entity {
				var health combat.Health
				require.NoError(t, codec.Decode(row.GetPayload(), &health))

				return health
			}
		}
	}

	require.FailNow(t, "the state has no health for the entity")

	return combat.Health{}
}

// World lifetime is still reported as per_shard to existing debug clients.
func TestDebugReportsPerWorldScope(t *testing.T) {
	t.Parallel()

	mods := game(0, server.DebugModule(), world.Module("scope", world.Singleton[MailLog](world.PerWorld)))
	opts := options(t, t.TempDir(), mods)
	opts.Debug = true

	debug, closeDebug := debugClient(serve(t, opts, mods))
	defer closeDebug()

	info, err := debug.Introspect(t.Context(), request(&worldv2.IntrospectRequest{}))
	require.NoError(t, err)

	scopes := make(map[string]bool)
	for _, typ := range info.Msg.GetTypes() {
		scopes[typ.GetName()] = typ.GetPerShard()
	}

	require.Contains(t, scopes, "scope.MailLog")
	assert.True(t, scopes["scope.MailLog"])
	require.Contains(t, scopes, "combat.DebugFlags")
	assert.False(t, scopes["combat.DebugFlags"])
}

// TestDebugService drives a shard through the debug service: pause it, step it, read its state,
// resume it. A session stays open through all of it.
func TestDebugService(t *testing.T) {
	t.Parallel()

	const players = 2

	mods := game(players, session.Module(), server.DebugModule())
	ticker := &recordingLink{}

	opts := options(t, t.TempDir(), mods)
	opts.Debug = true
	opts.Links = []server.Link{ticker}

	r := serve(t, opts, mods)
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
	info, err := debug.Introspect(ctx, request(&worldv2.IntrospectRequest{}))
	require.NoError(t, err)

	hash := catalog.SchemaHash()

	assert.Equal(t, uint32(testTickRate), info.Msg.GetTickRate())
	assert.Equal(t, catalog.Epoch(), info.Msg.GetProtocolEpoch())
	assert.Equal(t, hash[:], info.Msg.GetSchemaHash())
	assert.Equal(t, opts.Lock, info.Msg.GetLock())
	assert.Equal(t, r.host.StreamEpoch(), info.Msg.GetStreamEpoch())

	sim, err := world.NewWithOptions(world.Options{}, mods...)
	require.NoError(t, err)

	schedule := sim.Schedule()
	require.Len(t, info.Msg.GetSystems(), len(schedule))

	for i, sys := range schedule {
		got := info.Msg.GetSystems()[i]
		assert.Equal(t, sys.Name, got.GetName())
		assert.Equal(t, string(sys.Stage), got.GetStage(), sys.Name)
		assert.True(t, slices.Equal(sys.Reads, got.GetReads()), "%s reads %v", sys.Name, got.GetReads())
		assert.True(t, slices.Equal(sys.Writes, got.GetWrites()), "%s writes %v", sys.Name, got.GetWrites())
		assert.True(t, slices.Equal(sys.Commands, got.GetCommands()), "%s commands %v", sys.Name, got.GetCommands())
	}

	require.Len(t, info.Msg.GetInitSystems(), 1)
	assert.Equal(t, "seed.SeedPlayers", info.Msg.GetInitSystems()[0].GetName())

	// Every type of the schema is listed. The ones on the wire carry their ID; an internal
	// signal, which never leaves the shard, has none.
	require.Len(t, info.Msg.GetTypes(), len(sim.Schema()))

	onWire := 0

	for _, typ := range info.Msg.GetTypes() {
		entry, ok := catalog.ByName(typ.GetName())
		if !ok {
			assert.Zero(t, typ.GetTypeId(), typ.GetName())
			assert.Equal(t, "signal", typ.GetKind(), typ.GetName())
			assert.False(t, typ.GetExternal(), typ.GetName())

			continue
		}

		onWire++

		assert.Equal(t, entry.ID, typ.GetTypeId(), typ.GetName())

		if typ.GetName() == "combat.Health" {
			assert.Equal(t, "component", typ.GetKind())
			assert.Equal(t, "public", typ.GetVisibility())
		}

		if typ.GetName() == "debug.ResetRequested" {
			assert.True(t, typ.GetExternal())
			assert.Equal(t, []string{"host"}, typ.GetSenders())
		}
	}

	assert.Equal(t, len(catalog.Entries()), onWire)

	// A step is for a paused shard.
	_, err = debug.Step(ctx, request(&worldv2.StepRequest{Ticks: 1}))
	requireCode(t, connect.CodeFailedPrecondition, err)

	// Pause: the shard stops at a boundary, and stays there. The session stays open.
	paused, err := debug.Pause(ctx, request(&worldv2.PauseRequest{}))
	require.NoError(t, err)

	at := world.TickNum(paused.Msg.GetTickHeight())
	require.GreaterOrEqual(t, at, world.TickNum(10))
	require.Eventually(t, func() bool { return l.tick() == at }, 30*time.Second, time.Millisecond)

	// Many tick intervals pass, and no tick runs.
	time.Sleep(50 * time.Millisecond) // 20 tick intervals: an absence cannot be waited for any other way.

	got := state(t, debug, &worldv2.GetStateRequest{})
	assert.True(t, got.GetIsPaused())
	assert.Equal(t, uint64(at), got.GetTickHeight())
	assert.Equal(t, at, ticker.committed())
	assert.Equal(t, at, l.tick())
	assert.True(t, l.open())

	// A session that opens while the shard is paused is given its baseline all the same.
	late := newPlayer(t, 1, r.url, catalog)
	lateStream, err := late.open(nil)
	require.NoError(t, err)

	t.Cleanup(late.closeIdle)

	require.Eventually(t, func() bool { return lateStream.tick() == at }, 30*time.Second, time.Millisecond)

	// Read the state: every entity, every table, each value in its wire bytes and as JSON.
	require.Len(t, got.GetEntities(), players)
	assert.NotZero(t, got.GetDigest())

	hero := got.GetEntities()[0]
	assert.Equal(t, string(playerIdentity(0)), hero.GetOwner())
	assert.Zero(t, hero.GetParent())

	before := heroHealth(t, catalog, got, hero.GetId())
	assert.Equal(t, heroHP, before.HP)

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

	// What the state says of the public tables is what the session's mirror holds: the debugger
	// and a client see one shard.
	assert.Positive(t, requireMirrorHolds(t, got, l.held()))

	// A selection, without the JSON and the entities.
	some := state(t, debug, &worldv2.GetStateRequest{
		Types: []string{"combat.Health", "combat.DebugFlags"}, OmitJson: true, OmitEntities: true,
	})
	require.Len(t, some.GetTables(), 1)
	require.Len(t, some.GetSingletons(), 1)
	assert.Empty(t, some.GetEntities())
	assert.Empty(t, some.GetQueues())
	assert.Empty(t, some.GetTables()[0].GetRows()[0].GetJson())
	assert.NotEmpty(t, some.GetTables()[0].GetRows()[0].GetPayload())
	assert.Equal(t, "combat.DebugFlags", some.GetSingletons()[0].GetName())

	// Step: a command sent to a paused shard waits, and runs in the first tick that is stepped.
	// A paused shard still takes what arrives, and the step is asked for once it has the command.
	p.hit(l)
	require.Eventually(t, func() bool { return r.host.SessionStats().Admitted == 1 }, 30*time.Second, time.Millisecond)

	stepped, err := debug.Step(ctx, request(&worldv2.StepRequest{Ticks: 1}))
	require.NoError(t, err)
	require.Equal(t, uint64(at+1), stepped.Msg.GetTickHeight())
	require.Eventually(t, func() bool { return p.answers(1) == 1 }, 30*time.Second, time.Millisecond)

	after := heroHealth(t, catalog, state(t, debug, &worldv2.GetStateRequest{}), hero.GetId())
	assert.Equal(t, before.HP-1, after.HP, "the hit landed in the stepped tick")

	// Step N: exactly N ticks, and the shard is paused again.
	stepped, err = debug.Step(ctx, request(&worldv2.StepRequest{Ticks: 7}))
	require.NoError(t, err)
	require.Equal(t, uint64(at+8), stepped.Msg.GetTickHeight())
	require.Eventually(t, func() bool { return l.tick() == at+8 && lateStream.tick() == at+8 },
		30*time.Second, time.Millisecond)

	time.Sleep(50 * time.Millisecond) // As above: nothing runs after the step.

	got = state(t, debug, &worldv2.GetStateRequest{OmitJson: true})
	assert.True(t, got.GetIsPaused())
	assert.Equal(t, uint64(at+8), got.GetTickHeight())
	assert.Equal(t, at+8, ticker.committed())

	// A step has a bound.
	_, err = debug.Step(ctx, request(&worldv2.StepRequest{Ticks: 1_000_000}))
	requireCode(t, connect.CodeInvalidArgument, err)

	// Resume: the loop runs again, on the same sessions, which missed nothing.
	_, err = debug.Resume(ctx, request(&worldv2.ResumeRequest{}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return l.tick() >= at+40 }, 30*time.Second, time.Millisecond)

	got = state(t, debug, &worldv2.GetStateRequest{OmitJson: true, OmitEntities: true})
	assert.False(t, got.GetIsPaused())
	assert.True(t, l.open())
	assert.True(t, lateStream.open())

	l.mu.Lock()
	assert.Zero(t, l.mirror.Gaps(), "the session got a frame for every tick, paused or not")
	l.mu.Unlock()

	// Reset: the run ends, and the next tick starts it over. The hero has its hit point back.
	_, err = debug.Reset(ctx, request(&worldv2.ResetRequest{}))
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		now := state(t, debug, &worldv2.GetStateRequest{Types: []string{"combat.Health"}})
		if len(now.GetEntities()) != players {
			return false
		}

		return heroHealth(t, catalog, now, now.GetEntities()[0].GetId()).HP == heroHP
	}, 30*time.Second, 5*time.Millisecond)

	// The session followed the reset: paused again, its mirror holds what the shard holds now.
	paused, err = debug.Pause(ctx, request(&worldv2.PauseRequest{}))
	require.NoError(t, err)

	at = world.TickNum(paused.Msg.GetTickHeight())

	require.Eventually(t, func() bool { return l.tick() == at }, 30*time.Second, time.Millisecond)
	assert.Positive(t, requireMirrorHolds(t, state(t, debug, &worldv2.GetStateRequest{}), l.held()))

	require.NoError(t, r.stop())
}

// SlowTick makes a tick last long enough for the journal's writer to take the tick's record
// before the tick commits, as a heavy tick does: the tick's commit record then waits for the
// next tick's batch.
type SlowTick struct{}

// Run implements the system.
func (SlowTick) Run(world.Tick) { time.Sleep(5 * time.Millisecond) }

// TestPauseAndStepMakeTheLastTickDurable: a tick's commit record goes to storage with the next
// tick's record, and a paused shard runs no next tick: its last tick stayed short of durable for
// as long as it was paused, and its links were never told they could publish it. Pause, and Step,
// which leaves the shard paused, hand the commit record to the journal's writer at once, and the
// links are told when the writer has synced it.
func TestPauseAndStepMakeTheLastTickDurable(t *testing.T) {
	t.Parallel()

	mods := game(1, session.Module(), server.DebugModule(), world.Module("slow", world.System(SlowTick{})))
	ticker := &recordingLink{}

	opts := options(t, t.TempDir(), mods)
	opts.Debug = true
	opts.Links = []server.Link{ticker}
	// A tick interval well above the slow tick and a batch's sync: the writer waits between ticks
	// and takes each tick's record as soon as it is appended.
	opts.TickRate = world.DefaultTickRate

	r := serve(t, opts, mods)

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	ctx := t.Context()
	interval := time.Second / world.DefaultTickRate

	require.Eventually(t, func() bool { return ticker.committed() >= 5 }, 30*time.Second, time.Millisecond)

	paused, err := debug.Pause(ctx, request(&worldv2.PauseRequest{}))
	require.NoError(t, err)

	start := time.Now()
	at := world.TickNum(paused.Msg.GetTickHeight())

	require.Eventually(t, func() bool { return ticker.toldDurable() == at }, 30*time.Second, 100*time.Microsecond,
		"paused at tick %d, and the link was not told the tick is durable", at)
	t.Logf("paused at tick %d: the link was told it is durable after %s (a tick interval is %s)",
		at, time.Since(start), interval)

	// One tick, so that the writer is idle when its record comes, as it is after the pause: ticks
	// stepped back to back can find it still syncing the one before, and their last commit record
	// then goes with its own record.
	stepped, err := debug.Step(ctx, request(&worldv2.StepRequest{Ticks: 1}))
	require.NoError(t, err)

	start = time.Now()
	at = world.TickNum(stepped.Msg.GetTickHeight())

	require.Eventually(t, func() bool { return ticker.toldDurable() == at }, 30*time.Second, 100*time.Microsecond,
		"stepped to tick %d, and the link was not told the tick is durable", at)
	t.Logf("stepped to tick %d: the link was told it is durable after %s", at, time.Since(start))

	require.NoError(t, r.stop())
}

// requireMirrorHolds checks that every public row of a state response is in what a mirror holds,
// byte for byte, and returns how many rows that was.
func requireMirrorHolds(t *testing.T, got *worldv2.GetStateResponse, held synctest.State) int {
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

// TestDebugServiceIsOptIn: a host without Options.Debug does not serve the debug service, and one
// whose game leaves the debug module out has no Reset.
func TestDebugServiceIsOptIn(t *testing.T) {
	t.Parallel()

	mods := game(1)

	closed := serve(t, options(t, t.TempDir(), mods), mods)
	debug, closeDebug := debugClient(closed)

	defer closeDebug()

	_, err := debug.Pause(t.Context(), request(&worldv2.PauseRequest{}))
	requireCode(t, connect.CodeUnimplemented, err)

	opts := options(t, t.TempDir(), mods)
	opts.Debug = true

	open := serve(t, opts, mods)
	debug, closeOpen := debugClient(open)

	defer closeOpen()

	_, err = debug.Reset(t.Context(), request(&worldv2.ResetRequest{}))
	requireCode(t, connect.CodeUnimplemented, err)
	require.ErrorContains(t, err, "DebugModule")

	_, err = debug.Pause(t.Context(), request(&worldv2.PauseRequest{}))
	require.NoError(t, err)
}

// TestDebugServiceRefusesOversizedRequests: the debug service has no authentication, so its
// requests are bounded as the session service's are. A request larger than
// session.DefaultMaxMessageBytes is refused with CodeResourceExhausted before it is decoded.
func TestDebugServiceRefusesOversizedRequests(t *testing.T) {
	t.Parallel()

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.Debug = true

	r := serve(t, opts, mods)
	debug, closeDebug := debugClient(r)

	defer closeDebug()

	_, err := debug.GetState(t.Context(), request(&worldv2.GetStateRequest{
		Types: []string{strings.Repeat("x", session.DefaultMaxMessageBytes)},
	}))
	requireCode(t, connect.CodeResourceExhausted, err)

	// A request within the limit is served.
	_, err = debug.GetState(t.Context(), request(&worldv2.GetStateRequest{OmitJson: true}))
	require.NoError(t, err)
}

// TestStepCancelsPromptlyOnShutdownAndRPCCancel: a large Step checks both the RPC context and
// the server's shutdown signal between ticks so SIGTERM or caller cancellation aborts promptly.
func TestStepCancelsPromptlyOnShutdownAndRPCCancel(t *testing.T) {
	t.Parallel()

	t.Run("rpc cancel", func(t *testing.T) {
		t.Parallel()

		var ran atomic.Int32

		slowTick := world.Module("slow", world.System(slowStepSystem{ran: &ran}))
		mods := game(1, slowTick)
		opts := options(t, t.TempDir(), mods)
		opts.Debug = true

		r := boot(t, opts, mods)
		r.host.StartPaused()
		r.start()

		debug, closeDebug := debugClient(r)
		defer closeDebug()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stepErr := make(chan error, 1)

		go func() {
			_, err := debug.Step(ctx, request(&worldv2.StepRequest{Ticks: 10_000}))
			stepErr <- err
		}()

		require.Eventually(t, func() bool { return ran.Load() >= 3 }, 5*time.Second, time.Millisecond)

		start := time.Now()

		cancel()

		requireCode(t, connect.CodeCanceled, <-stepErr)

		// Follow-up Pause through d.between proves the server-side Step loop itself aborted.
		_, err := debug.Pause(t.Context(), request(&worldv2.PauseRequest{}))
		require.NoError(t, err)
		assert.Less(t, time.Since(start), 5*time.Second)
		assert.Less(t, ran.Load(), int32(10_000))
	})

	t.Run("server shutdown", func(t *testing.T) {
		t.Parallel()

		var ran atomic.Int32

		slowTick := world.Module("slow", world.System(slowStepSystem{ran: &ran}))
		mods := game(1, slowTick)
		opts := options(t, t.TempDir(), mods)
		opts.Debug = true

		r := boot(t, opts, mods)
		r.host.StartPaused()
		r.start()

		debug, closeDebug := debugClient(r)
		defer closeDebug()

		stepErr := make(chan error, 1)

		go func() {
			_, err := debug.Step(t.Context(), request(&worldv2.StepRequest{Ticks: 10_000}))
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

type slowStepSystem struct {
	ran *atomic.Int32
}

func (s slowStepSystem) Run(world.Tick) {
	s.ran.Add(1)
	time.Sleep(2 * time.Millisecond)
}
