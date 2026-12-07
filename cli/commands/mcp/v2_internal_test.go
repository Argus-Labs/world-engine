package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/game"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"

	"github.com/argus-labs/world-engine/cli/internal/shardtest"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
	"github.com/argus-labs/world-engine/cli/pkg/docker"
)

// v2Tools calls the shard tools on one shard of the new runtime.
type v2Tools struct {
	t     *testing.T
	s     *mcpServer
	shard *shardtest.Shard
}

func newV2Tools(t *testing.T, opts shardtest.Options) *v2Tools {
	t.Helper()

	return &v2Tools{t: t, s: newMCPServer(), shard: shardtest.Start(t, opts)}
}

func (v *v2Tools) control(op string, ticks int) DebugControlOutput {
	v.t.Helper()

	out, err := v.s.debugControlHandler(v.t.Context(), mcp.CallToolRequest{}, DebugControlInput{
		ShardID: "game", Operation: op, Ticks: ticks, ShardURL: v.shard.URL, ManagementURL: v.shard.ManagementURL,
	})
	require.NoError(v.t, err)
	assert.Equal(v.t, "v2", out.Protocol)
	assert.Equal(v.t, op, out.Operation)

	return out
}

func (v *v2Tools) state(args GetStateInput) GetStateOutput {
	v.t.Helper()

	args.ShardID, args.ShardURL, args.ManagementURL = "game", v.shard.URL, v.shard.ManagementURL

	out, err := v.s.getStateHandler(v.t.Context(), mcp.CallToolRequest{}, args)
	require.NoError(v.t, err)
	assert.Equal(v.t, "v2", out.Protocol)
	assert.Equal(v.t, "game", out.InstanceName)
	assert.Len(v.t, out.Digest, 16)

	return out
}

func (v *v2Tools) send(command, payload string) SendCommandOutput {
	v.t.Helper()

	return v.sendAs("tester", command, payload)
}

func (v *v2Tools) sendAs(player, command, payload string) SendCommandOutput {
	v.t.Helper()

	out, err := v.s.sendCommandHandler(v.t.Context(), mcp.CallToolRequest{}, SendCommandInput{
		ShardID: "game", ShardURL: v.shard.URL, ManagementURL: v.shard.ManagementURL, CommandName: command,
		Payload: payload, PlayerID: player,
	})
	require.NoError(v.t, err)
	assert.Equal(v.t, "v2", out.Protocol)

	return out
}

// component reads one component of an entity as the tool returned it: the debug service's JSON.
func component(t *testing.T, entity EntityState, name string) map[string]any {
	t.Helper()

	raw, ok := entity.Components[name].(json.RawMessage)
	require.True(t, ok, "%s of entity %s is a %T", name, entity.ID, entity.Components[name])

	var value map[string]any
	require.NoError(t, json.Unmarshal(raw, &value))

	return value
}

func nicknamesOf(t *testing.T, entities []EntityState) []string {
	t.Helper()

	names := make([]string, 0, len(entities))
	for _, entity := range entities {
		names = append(
			names,
			component(t, entity, "game.PlayerTag")["Nickname"].(string),
		) //nolint:forcetypeassert // a string field
	}

	return names
}

func schemaNames(schemas []NamedSchema) []string {
	names := make([]string, 0, len(schemas))
	for _, schema := range schemas {
		names = append(names, schema.Name)
	}

	return names
}

// TestV2ShardThroughTheTools drives a shard on the new runtime with the four shard tools, each
// of which finds out by asking the shard that it is one: describe it, pause it, step it many
// ticks, read its state, send a command and see its effect in the state, resume it, and reset it.
func TestV2ShardThroughTheTools(t *testing.T) {
	t.Parallel()

	v := newV2Tools(t, shardtest.Options{Resettable: true})

	// introspect: the shard's types by wire name, in type-ID order, with the JSON a command takes.
	intro, err := v.s.introspectHandler(t.Context(), mcp.CallToolRequest{}, IntrospectInput{
		ShardID: "game", ManagementURL: v.shard.ManagementURL,
	})
	require.NoError(t, err)

	assert.Equal(t, "v2", intro.Protocol)
	assert.Equal(t, uint32(shardtest.TickRate), intro.TickRate)
	assert.Equal(t, []string{"game.AttackPlayer", "game.CreatePlayer"}, schemaNames(intro.Commands))
	assert.False(t, intro.Commands[0].Durable, "AttackPlayer is not durable")
	assert.True(t, intro.Commands[1].Durable, "the template marks CreatePlayer durable")
	assert.Equal(t, []string{"game.Gravestone", "game.Health", "game.PlayerTag"}, schemaNames(intro.Components))
	assert.Equal(t, []string{"game.NewPlayer", "game.PlayerDeath"}, schemaNames(intro.Events))
	assert.Equal(t, []string{"game.Presence"}, schemaNames(intro.Singletons))
	assert.Equal(t, map[string]any{
		"Target": map[string]any{"type": "string"},
		"Damage": map[string]any{"type": "integer", "format": "uint32"},
	}, intro.Commands[0].Schema["properties"])

	require.NotEmpty(t, intro.Systems)
	assert.Equal(t, "game.TrackSessions", intro.Systems[0].Name)
	assert.Equal(t, []string{"game.Presence"}, intro.Systems[0].Writes)

	// debug_control: pause, then step many ticks in one call.
	paused := v.control(debugOpPause, 0)
	assert.Equal(t, fmt.Sprintf("paused at tick %d", paused.TickHeight), paused.Status)

	stepped := v.control(debugOpStep, 30)
	assert.Equal(t, paused.TickHeight+30, stepped.TickHeight)
	assert.Equal(t, fmt.Sprintf("stepped to tick %d", stepped.TickHeight), stepped.Status)

	one := v.control(debugOpStep, 0)
	assert.Equal(t, stepped.TickHeight+1, one.TickHeight)

	// get_state: the state at that tick, in the debug service's rendering.
	state := v.state(GetStateInput{})
	assert.True(t, state.IsPaused)
	assert.Equal(t, one.TickHeight, state.TickHeight)
	assert.Equal(t, game.DefaultPlayers, state.EntityCount)
	assert.Equal(t, game.DefaultPlayers, state.Matched)
	assert.False(t, state.Truncated)
	require.Len(t, state.Entities, game.DefaultPlayers)

	first := state.Entities[0]
	assert.Equal(t, string(cardinal.HostIdentity), first.Owner)
	assert.Empty(t, first.Parent)
	assert.Len(t, first.Components, 2)
	assert.Equal(t, map[string]any{"Nickname": "default-0"}, component(t, first, "game.PlayerTag"))
	// A Go int is 64 bits on the wire, which the service shows as a decimal string.
	assert.Equal(t, map[string]any{"HP": "100"}, component(t, first, "game.Health"))
	assert.JSONEq(
		t,
		`{"Online": 0}`,
		string(state.Singletons["game.Presence"].(json.RawMessage)),
	) //nolint:forcetypeassert // set above

	// send_command on the paused shard: taken, and not run until the shard ticks.
	queued := v.send("AttackPlayer", `{"Target": "default-3", "Damage": 30}`)
	assert.Equal(t, "game.AttackPlayer", queued.CommandName)
	assert.Equal(t, "queued", queued.Reply)
	assert.Equal(t, one.TickHeight, queued.TickHeight)
	assert.Contains(t, queued.Message, "is queued and runs in its next tick")

	wounded := GetStateInput{Where: "game.Health.HP < 100"}
	assert.Zero(t, v.state(wounded).Matched, "no tick has run")

	v.control(debugOpStep, 0)

	// Its effect in the state: the where clause compares the 64-bit field as a number.
	hurt := v.state(wounded)
	require.Equal(t, 1, hurt.Matched)
	assert.Equal(t, game.DefaultPlayers, hurt.EntityCount)
	assert.Equal(t, []string{"default-3"}, nicknamesOf(t, hurt.Entities))
	assert.Equal(t, map[string]any{"HP": "70"}, component(t, hurt.Entities[0], "game.Health"))

	// resume, and a command on the running shard: the reply comes back with the tick that ran it.
	resumed := v.control(debugOpResume, 0)
	assert.Equal(t, "resumed", resumed.Status)

	created := v.send("game.CreatePlayer", `{"Nickname": "ada"}`)
	assert.Equal(t, "ok", created.Reply)
	assert.Empty(t, created.ReplyMessage)
	assert.Greater(t, created.TickHeight, one.TickHeight)
	assert.Equal(t, fmt.Sprintf("game.CreatePlayer ran in tick %d", created.TickHeight), created.Message)

	ada := v.state(GetStateInput{Where: `game.PlayerTag.Nickname == "ada"`})
	require.Equal(t, 1, ada.Matched)
	assert.False(t, ada.IsPaused)
	assert.Equal(t, game.DefaultPlayers+1, ada.EntityCount)
	assert.Equal(t, string(cardinal.PlayerIdentity("tester")), ada.Entities[0].Owner)

	// The same again is a second command, which the game's system rejects: the reply says why.
	taken := v.send("CreatePlayer", `{"Nickname": "ada"}`)
	assert.Equal(t, "rejected", taken.Reply)
	assert.Equal(t, `the nickname "ada" is taken`, taken.ReplyMessage)
	assert.Contains(t, taken.Message, `was answered "rejected"`)

	// A kill leaves a gravestone, whose tick is an unsigned 64-bit field.
	killed := v.send("AttackPlayer", `{"Target": "default-5", "Damage": 1000}`)
	require.Equal(t, "ok", killed.Reply)

	graves := v.state(GetStateInput{Find: []string{"game.Gravestone"}, Match: matchExact})
	require.Equal(t, 1, graves.Matched)
	assert.Equal(t, map[string]any{
		"Nickname": "default-5", "DiedAt": strconv.FormatUint(killed.TickHeight, 10),
	}, component(t, graves.Entities[0], "game.Gravestone"))

	since := v.state(GetStateInput{Where: fmt.Sprintf("game.Gravestone.DiedAt == %d", killed.TickHeight)})
	assert.Equal(t, 1, since.Matched)

	// reset: needs a paused shard, and leaves it paused on the state its Init systems build.
	_, err = v.s.debugControlHandler(t.Context(), mcp.CallToolRequest{}, DebugControlInput{
		ShardID: "game", Operation: debugOpReset, ManagementURL: v.shard.ManagementURL,
	})
	require.ErrorContains(t, err, "the shard is not paused")

	v.control(debugOpPause, 0)

	reset := v.control(debugOpReset, 0)
	assert.Contains(t, reset.Status, "reset: the run was wiped and its Init systems ran; paused at tick ")

	fresh := v.state(GetStateInput{})
	assert.True(t, fresh.IsPaused)
	assert.Equal(t, reset.TickHeight, fresh.TickHeight)
	assert.Equal(t, game.DefaultPlayers, fresh.EntityCount)
	assert.NotContains(t, nicknamesOf(t, fresh.Entities), "ada")
	assert.Contains(t, nicknamesOf(t, fresh.Entities), "default-5")

	v.control(debugOpResume, 0)
}

// TestV2QueuedCommandsOfAPlayerAllRun: on a paused shard, two send_command calls of one player
// are both queued, and one step runs both. Each call opens a session of its own, which goes on in
// the sequence space of the player's session before, so the command that waits there stays. The
// command of another player, in a space of its own, waits beside them.
func TestV2QueuedCommandsOfAPlayerAllRun(t *testing.T) {
	t.Parallel()

	v := newV2Tools(t, shardtest.Options{})
	paused := v.control(debugOpPause, 0)

	for _, sent := range []struct{ player, nickname string }{
		{"tester", "ada"}, {"tester", "grace"}, {"other", "linus"},
	} {
		queued := v.sendAs(sent.player, "CreatePlayer", fmt.Sprintf(`{"Nickname": %q}`, sent.nickname))
		assert.Equal(t, "queued", queued.Reply, sent.nickname)
		assert.Equal(t, paused.TickHeight, queued.TickHeight)
		assert.Contains(t, queued.Message, "is queued and runs in its next tick")
	}

	created := GetStateInput{Where: `game.PlayerTag.Nickname in ["ada", "grace", "linus"]`}
	assert.Zero(t, v.state(created).Matched, "no tick has run")

	stepped := v.control(debugOpStep, 0)
	assert.Equal(t, paused.TickHeight+1, stepped.TickHeight)

	ran := v.state(created)
	assert.ElementsMatch(t, []string{"ada", "grace", "linus"}, nicknamesOf(t, ran.Entities))
}

// TestV2GetStateFilters: find, match, where and max_entities on a shard of the new runtime.
func TestV2GetStateFilters(t *testing.T) {
	t.Parallel()

	v := newV2Tools(t, shardtest.Options{})
	v.control(debugOpPause, 0)

	tests := []struct {
		name    string
		args    GetStateInput
		matched int
		shown   int
	}{
		{"everything", GetStateInput{}, 10, 10},
		{"a limit", GetStateInput{MaxEntities: 3}, 10, 3},
		{"no limit", GetStateInput{MaxEntities: -1}, 10, 10},
		{"find by wire name", GetStateInput{Find: []string{"game.Health"}}, 10, 10},
		{"find exact", GetStateInput{Find: []string{"game.Health"}, Match: matchExact}, 0, 0},
		{
			"find both, exactly",
			GetStateInput{Find: []string{"game.Health", "game.PlayerTag"}, Match: matchExact},
			10,
			10,
		},
		{"find a component nothing has", GetStateInput{Find: []string{"game.Gravestone"}}, 0, 0},
		{"where on a string", GetStateInput{Where: `game.PlayerTag.Nickname in ["default-1", "default-2"]`}, 2, 2},
		{"where on a number", GetStateInput{Where: "game.Health.HP >= 100 && game.Health.HP + 1 == 101"}, 10, 10},
		{"where with a limit still counts", GetStateInput{Where: "game.Health.HP > 0", MaxEntities: 4}, 10, 4},
		{"where on the owner", GetStateInput{Where: `_owner == "host"`}, 10, 10},
		{"where on the entity ID", GetStateInput{Where: `_id != "" && _id != "not an ID"`}, 10, 10},
		// A component the entity lacks: reading a field of it is no match, comparing it whole
		// to nil is true, and so it is for a module the state holds no component of.
		{"a field of a missing component", GetStateInput{Where: `game.Gravestone.Nickname == "x"`}, 0, 0},
		{"a missing component is nil", GetStateInput{Where: "game.Gravestone == nil"}, 10, 10},
		{"a field of a component of an unknown module", GetStateInput{Where: "arena.Seat.Taken"}, 0, 0},
		{"a guard", GetStateInput{Where: "game.Gravestone == nil || game.Gravestone.DiedAt > 5"}, 10, 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.args.ShardID, tt.args.ManagementURL = "game", v.shard.ManagementURL

			out, err := v.s.getStateHandler(t.Context(), mcp.CallToolRequest{}, tt.args)
			require.NoError(t, err)

			assert.Equal(t, 10, out.EntityCount)
			assert.Equal(t, tt.matched, out.Matched)
			assert.Len(t, out.Entities, tt.shown)
			assert.Equal(t, tt.shown < tt.matched, out.Truncated)
		})
	}

	// An error that is not a missing component is returned.
	_, err := v.s.getStateHandler(t.Context(), mcp.CallToolRequest{}, GetStateInput{
		ShardID: "game", ManagementURL: v.shard.ManagementURL, Where: "game.Health.HP",
	})
	require.ErrorContains(t, err, "where clause")

	_, err = v.s.getStateHandler(t.Context(), mcp.CallToolRequest{}, GetStateInput{
		ShardID: "game", ManagementURL: v.shard.ManagementURL, Where: `game.PlayerTag.Nickname.Nope == 1`,
	})
	require.ErrorContains(t, err, "failed to run where clause")
}

func TestV2WhereReads(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{"game.Health", "game.PlayerTag"},
		v2WhereReads(`game.Health.HP > 5 && game.PlayerTag.Nickname == "a" && game.Gravestone == nil && _id != "1"`))
	assert.Equal(t, []string{"game.Health"}, v2WhereReads(`game["Health"].HP > 5`))
	assert.Empty(t, v2WhereReads("game.Health == nil"))
	assert.Empty(t, v2WhereReads("not ( an expression"))
}

// TestV2SendCommandRefusals: what cannot be sent is an error of the call, with nothing sent.
func TestV2SendCommandRefusals(t *testing.T) {
	t.Parallel()

	v := newV2Tools(t, shardtest.Options{})

	send := func(command, payload string) error {
		_, err := v.s.sendCommandHandler(t.Context(), mcp.CallToolRequest{}, SendCommandInput{
			ShardID: "game", ShardURL: v.shard.URL, ManagementURL: v.shard.ManagementURL,
			CommandName: command, Payload: payload,
		})

		return err
	}

	require.ErrorContains(t, send("create-player", `{}`), "the shard has: game.AttackPlayer, game.CreatePlayer")
	require.ErrorContains(t, send("CreatePlayer", `{"nickname": 1}`), "the JSON is not a game.CreatePlayer")
	require.ErrorContains(t, send("CreatePlayer", `not json`), "the JSON is not a game.CreatePlayer")

	// The default identity is the one the first Cardinal's path uses.
	out, err := v.s.sendCommandHandler(t.Context(), mcp.CallToolRequest{}, SendCommandInput{
		ShardID: "game", ShardURL: v.shard.URL, ManagementURL: v.shard.ManagementURL,
		CommandName: "CreatePlayer", Payload: `{"Nickname": "bob"}`,
	})
	require.NoError(t, err)
	assert.Equal(t, "ok", out.Reply)

	bob := v.state(GetStateInput{Where: `game.PlayerTag.Nickname == "bob"`})
	require.Equal(t, 1, bob.Matched)
	assert.Equal(t, string(cardinal.PlayerIdentity(defaultDevPlayerID)), bob.Entities[0].Owner)
}

// firstCardinalDebug is the debug service of a shard of the first Cardinal.
type firstCardinalDebug struct {
	cardinalv1connect.UnimplementedDebugServiceHandler
}

func (firstCardinalDebug) Pause(
	context.Context, *connect.Request[cardinalv1.PauseRequest],
) (*connect.Response[cardinalv1.PauseResponse], error) {
	return connect.NewResponse(&cardinalv1.PauseResponse{TickHeight: 42}), nil
}

func (firstCardinalDebug) Step(
	context.Context, *connect.Request[cardinalv1.StepRequest],
) (*connect.Response[cardinalv1.StepResponse], error) {
	return connect.NewResponse(&cardinalv1.StepResponse{TickHeight: 43}), nil
}

// TestProtocolChoice: a tool asks the shard which service it speaks unless the caller says, and
// a shard of the first Cardinal is driven as it always was.
func TestProtocolChoice(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.Handle(cardinalv1connect.NewDebugServiceHandler(firstCardinalDebug{}))

	v1 := httptest.NewServer(mux)
	t.Cleanup(v1.Close)

	v := newV2Tools(t, shardtest.Options{})
	call := mcp.CallToolRequest{}

	control := func(url, protocol string) (DebugControlOutput, error) {
		return v.s.debugControlHandler(t.Context(), call, DebugControlInput{
			ShardID: "game", Operation: debugOpPause, ShardURL: url, Project: "test", Protocol: protocol,
		})
	}

	controlAt := func(management, protocol string) (DebugControlOutput, error) {
		return v.s.debugControlHandler(t.Context(), call, DebugControlInput{
			ShardID: "game", Operation: debugOpPause, ManagementURL: management, Protocol: protocol,
		})
	}

	// auto on a v1 shard: the v1 path, and its answer.
	for _, protocol := range []string{"", "auto", "v1"} {
		out, err := control(v1.URL, protocol)
		require.NoError(t, err, protocol)
		assert.Equal(t, DebugControlOutput{Operation: debugOpPause, TickHeight: 42, Status: "paused at tick 42"}, out)
	}

	// Forced to v2 with no management listener named, the call says where a v2 shard's debug
	// service is.
	_, err := control(v1.URL, "v2")
	require.ErrorContains(t, err, "pass management_url")

	// Forced to v2 on a listener that is not one, the call says what it expected.
	_, err = controlAt(v1.URL, "v2")
	require.ErrorContains(t, err, "did not answer at management_url")
	require.ErrorContains(t, err, "CARDINAL_DEBUG=true")

	// Forced to v1 on a v2 shard, the first Cardinal's service is not there to answer.
	_, err = control(v.shard.URL, "v1")
	require.ErrorContains(t, err, `failed to pause shard "game"`)

	_, paused := v.shard.Tick()
	assert.False(t, paused)

	out, err := controlAt(v.shard.ManagementURL, "V2")
	require.NoError(t, err)
	assert.Equal(t, "v2", out.Protocol)

	_, err = control(v.shard.URL, "v3")
	require.ErrorContains(t, err, "protocol must be one of auto, v1, v2")

	// Every shard tool takes the input, and refuses one it does not know.
	_, err = v.s.introspectHandler(
		t.Context(),
		call,
		IntrospectInput{ShardID: "game", ManagementURL: v.shard.ManagementURL, Protocol: "v3"},
	)
	require.ErrorContains(t, err, "protocol must be one of")

	_, err = v.s.getStateHandler(
		t.Context(),
		call,
		GetStateInput{ShardID: "game", ManagementURL: v.shard.ManagementURL, Protocol: "v3"},
	)
	require.ErrorContains(t, err, "protocol must be one of")

	_, err = v.s.sendCommandHandler(t.Context(), call, SendCommandInput{
		ShardID: "game", ShardURL: v.shard.URL, CommandName: "CreatePlayer", Protocol: "v3",
	})
	require.ErrorContains(t, err, "protocol must be one of")

	// A v1 step of several ticks is one request per tick.
	step, err := v.s.debugControlHandler(t.Context(), call, DebugControlInput{
		ShardID: "game", Operation: debugOpStep, Ticks: 3, ShardURL: v1.URL, Project: "test",
	})
	require.NoError(t, err)
	assert.Equal(t, DebugControlOutput{Operation: debugOpStep, TickHeight: 43, Status: "stepped to tick 43"}, step)

	_, err = v.s.debugControlHandler(t.Context(), call, DebugControlInput{
		ShardID: "game", Operation: debugOpStep, Ticks: -1, ShardURL: v1.URL,
	})
	require.ErrorContains(t, err, "ticks must not be negative")
}

// TestV2ToolsAcceptTheirNewInputs: the inputs this path adds are declared, so the strict handler
// that refuses unknown parameters lets them through.
func TestV2ToolsAcceptTheirNewInputs(t *testing.T) {
	t.Parallel()

	assert.Contains(t, declaredArgNames[DebugControlInput](), "shard_url")
	assert.Contains(t, declaredArgNames[DebugControlInput](), "ticks")

	for name, declared := range map[string]map[string]struct{}{
		"debug_control": declaredArgNames[DebugControlInput](),
		"introspect":    declaredArgNames[IntrospectInput](),
		"get_state":     declaredArgNames[GetStateInput](),
		"send_command":  declaredArgNames[SendCommandInput](),
	} {
		assert.Contains(t, declared, "protocol", name)
		assert.Contains(t, declared, "management_url", name)
	}
}

// TestV2ToolsReachTheManagementListener: the tools reach a v2 shard's debug service at its
// management listener only. The address players reach does not serve it, and send_command needs
// both addresses: its description from the management listener, its session at shard_url.
func TestV2ToolsReachTheManagementListener(t *testing.T) {
	t.Parallel()

	v := newV2Tools(t, shardtest.Options{})
	call := mcp.CallToolRequest{}

	// The session address named as the management listener answers as no shard on the new
	// runtime, and the shard keeps running.
	_, err := v.s.debugControlHandler(t.Context(), call, DebugControlInput{
		ShardID: "game", Operation: debugOpPause, ManagementURL: v.shard.URL,
	})
	require.ErrorContains(t, err, "did not answer at management_url")

	_, paused := v.shard.Tick()
	assert.False(t, paused)

	_, err = v.s.getStateHandler(t.Context(), call, GetStateInput{
		ShardID: "game", ShardURL: v.shard.URL, Protocol: "v2",
	})
	require.ErrorContains(t, err, "pass management_url")

	_, err = v.s.sendCommandHandler(t.Context(), call, SendCommandInput{
		ShardID: "game", ManagementURL: v.shard.ManagementURL, CommandName: "CreatePlayer",
		Payload: `{"Nickname": "zed"}`,
	})
	require.ErrorContains(t, err, "needs shard_url")

	none := v.state(GetStateInput{Where: `game.PlayerTag.Nickname == "zed"`})
	assert.Zero(t, none.Matched)
}

// TestV2ToolsSendTheManagementToken: the tools send the operator's token from
// CARDINAL_MANAGEMENT_TOKEN to a shard's management listener on this machine, a shard that
// requires one refuses them without it with an error that names the setting, and the token is
// never sent off the machine. Not parallel: it sets the variable.
func TestV2ToolsSendTheManagementToken(t *testing.T) {
	t.Setenv(shardv2.TokenEnv, "")

	v := newV2Tools(t, shardtest.Options{ManagementToken: "s3cret"})
	call := mcp.CallToolRequest{}

	pause := func(management string) (DebugControlOutput, error) {
		return v.s.debugControlHandler(t.Context(), call, DebugControlInput{
			ShardID: "game", Operation: debugOpPause, ManagementURL: management,
		})
	}

	_, err := pause(v.shard.ManagementURL)
	require.ErrorContains(t, err, "needs the operator's token")
	require.ErrorContains(t, err, shardv2.TokenEnv)

	_, paused := v.shard.Tick()
	require.False(t, paused)

	t.Setenv(shardv2.TokenEnv, "s3cret")

	out, err := pause(v.shard.ManagementURL)
	require.NoError(t, err)
	assert.Equal(t, "v2", out.Protocol)

	_, paused = v.shard.Tick()
	assert.True(t, paused)

	// Another machine's listener is not sent the token: the call is refused before anything is
	// sent.
	_, err = pause("http://shard.example.com:5001")
	require.ErrorContains(t, err, "refusing to send "+shardv2.TokenEnv)
}

// TestV2ToolsReachAShardOfTheRunningWorld: a call that names neither management_url nor
// shard_url is to an instance of the running world, which the tools reach at the management
// listener its container publishes, with the token the container keeps: not the operator's from
// the environment. A forced v2 call to an instance whose container publishes none says so.
// Not parallel: it clears the variable.
func TestV2ToolsReachAShardOfTheRunningWorld(t *testing.T) {
	t.Setenv(shardv2.TokenEnv, "")

	v := newV2Tools(t, shardtest.Options{ManagementToken: "c0nta1ner"})
	v.s.worlds.management = func(_ context.Context, project, instance string) (shardv2.Management, error) {
		if project != "demo" || instance != "game" {
			return shardv2.Management{}, docker.ErrNoManagement
		}

		return v.shard.Management(), nil
	}

	call := mcp.CallToolRequest{}

	out, err := v.s.debugControlHandler(t.Context(), call, DebugControlInput{
		ShardID: "game", Project: "demo", Operation: debugOpPause,
	})
	require.NoError(t, err)
	assert.Equal(t, "v2", out.Protocol)

	_, paused := v.shard.Tick()
	require.True(t, paused)

	intro, err := v.s.introspectHandler(t.Context(), call, IntrospectInput{ShardID: "game", Project: "demo"})
	require.NoError(t, err)
	assert.Equal(t, "v2", intro.Protocol)

	_, err = v.s.debugControlHandler(t.Context(), call, DebugControlInput{
		ShardID: "lobby", Project: "demo", Operation: debugOpResume, Protocol: "v2",
	})
	require.ErrorContains(t, err, "restart the world with this CLI, or pass management_url")
	assert.NotContains(t, err.Error(), "c0nta1ner", "an error prints no token")
}
