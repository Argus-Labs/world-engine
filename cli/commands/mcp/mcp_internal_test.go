package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/expr-lang/expr"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/rotisserie/eris"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/argus-labs/world-engine/pkg/micro"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"

	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	"github.com/argus-labs/world-engine/cli/pkg/local"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
	"github.com/argus-labs/world-engine/cli/pkg/worldstatus"
)

func TestBuildMCPServer_RegistersAllTools(t *testing.T) {
	t.Parallel()

	srv := NewServer()
	require.NotNil(t, srv)
}

// An empty instance_name resolves to the shard's first instance without a
// container lookup, so send_command keeps working exactly as before for
// callers that don't target a specific pod.
func TestResolveInstanceName_EmptyDefaultsToShardID(t *testing.T) {
	t.Parallel()

	got, err := resolveInstanceName(context.Background(), "", "game", "")
	require.NoError(t, err)
	assert.Equal(t, "game", got)
}

func TestPingHandler(t *testing.T) {
	t.Parallel()

	result, err := pingHandler(context.Background(), mcp.CallToolRequest{})
	require.NoError(t, err)
	require.NotNil(t, result)

	require.Len(t, result.Content, 1)
	textContent, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	assert.Equal(t, "cardinal-mcp is running", textContent.Text)
}

// -------------------------------------------------------------------------------------------------
// SendCommandInput validation tests
// -------------------------------------------------------------------------------------------------

func TestSendCommandInput_Validate_Valid(t *testing.T) {
	t.Parallel()

	input := SendCommandInput{
		ShardID:     "game",
		CommandName: "create-player",
		Payload:     `{"name": "test"}`,
	}

	err := input.validate()
	require.NoError(t, err)

	assert.Empty(t, input.ShardURL) // resolved from the running containers in the handler, not validate()
	assert.Equal(t, defaultDevPlayerID, input.PlayerID)
	assert.JSONEq(t, `{"name": "test"}`, input.Payload) // The payload keeps the same JSON value.
}

func TestSendCommandInput_Validate_MissingShardID(t *testing.T) {
	t.Parallel()

	input := SendCommandInput{CommandName: "create-player"}

	err := input.validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shard_id is required")
}

func TestSendCommandInput_Validate_MissingCommandName(t *testing.T) {
	t.Parallel()

	input := SendCommandInput{ShardID: "game"}

	err := input.validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "command_name is required")
}

func TestSendCommandInput_Validate_NilPayload(t *testing.T) {
	t.Parallel()

	input := SendCommandInput{
		ShardID:     "game",
		CommandName: "create-player",
		Payload:     "",
	}

	err := input.validate()
	require.NoError(t, err)
	assert.Equal(t, "{}", input.Payload) // An empty payload defaults to an empty JSON object.
}

func TestSendCommandInput_Validate_CustomDefaults(t *testing.T) {
	t.Parallel()

	input := SendCommandInput{
		ShardID:     "game",
		CommandName: "create-player",
		ShardURL:    "http://custom:9999",
		PlayerID:    "custom-player",
	}

	err := input.validate()
	require.NoError(t, err)

	assert.Equal(t, "http://custom:9999", input.ShardURL)
	assert.Equal(t, "custom-player", input.PlayerID)
}

// -------------------------------------------------------------------------------------------------
// ensureDeadline tests
// -------------------------------------------------------------------------------------------------

func TestEnsureDeadline_AppliesFallbackWhenNoDeadline(t *testing.T) {
	t.Parallel()

	fallback := 5 * time.Second

	newCtx, cancel := ensureDeadline(context.Background(), fallback)
	defer cancel()

	deadline, ok := newCtx.Deadline()
	require.True(t, ok, "expected deadline to be set")
	assert.WithinDuration(t, time.Now().Add(fallback), deadline, 1*time.Second)
}

func TestEnsureDeadline_PreservesExistingDeadline(t *testing.T) {
	t.Parallel()

	ctx, existingCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer existingCancel()

	expectedDeadline, _ := ctx.Deadline()

	newCtx, cancel := ensureDeadline(ctx, 30*time.Second)
	defer cancel()

	deadline, ok := newCtx.Deadline()
	require.True(t, ok)
	assert.Equal(t, expectedDeadline, deadline, "existing deadline should not be overwritten")
}

func TestEnsureDeadline_ReturnedCancelIsNoOpWhenDeadlineExists(t *testing.T) {
	t.Parallel()

	ctx, existingCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer existingCancel()

	newCtx, cancel := ensureDeadline(ctx, 30*time.Second)
	cancel() // should be a no-op

	select {
	case <-newCtx.Done():
		t.Fatal("cancel from ensureDeadline should not cancel context when deadline already existed")
	default:
	}
}

// -------------------------------------------------------------------------------------------------
// container helper tests (world status → MCP shape)
// -------------------------------------------------------------------------------------------------

func TestClampTail(t *testing.T) {
	t.Parallel()
	assert.Equal(t, defaultLogTailLines, clampTail(0))
	assert.Equal(t, defaultLogTailLines, clampTail(-5))
	assert.Equal(t, int32(500), clampTail(500))
	assert.Equal(t, maxLogTailLines, clampTail(999999))
}

func TestToShardPools(t *testing.T) {
	t.Parallel()

	status := []worldstatus.PoolStatus{{
		ShardID:  "gameplay",
		PoolSize: 2,
		Image:    "rampage-gameplay-shard",
		Phase:    "Running",
		Instances: []worldstatus.InstanceStatus{
			{
				Name:         "gameplay",
				Runtime:      "cardinal-gameplay-pool-0",
				Phase:        "Running",
				Ready:        true,
				RestartCount: 1,
				Age:          "5m",
			},
			{Name: "gameplay-2", Runtime: "cardinal-gameplay-pool-1", Phase: "Pending", Ready: false},
		},
	}}

	pools := toShardPools(status)
	require.Len(t, pools, 1)
	assert.Equal(t, "gameplay", pools[0].ShardID)
	assert.Equal(t, int32(2), pools[0].PoolSize)
	require.Len(t, pools[0].Instances, 2)
	assert.Equal(t, "cardinal-gameplay-pool-0", pools[0].Instances[0].Container)
	assert.True(t, pools[0].Instances[0].Ready)
	assert.Equal(t, int32(1), pools[0].Instances[0].RestartCount)
	assert.False(t, pools[0].Instances[1].Ready)
}

func TestShardContainers(t *testing.T) {
	t.Parallel()

	status := []worldstatus.PoolStatus{
		{ShardID: "gameplay", Instances: []worldstatus.InstanceStatus{
			{Name: "gameplay", Runtime: "pod-a"},
			{Name: "gameplay-2", Runtime: "pod-b"},
		}},
		{ShardID: "lobby", Instances: []worldstatus.InstanceStatus{
			{Name: "lobby", Runtime: "pod-c"},
		}},
	}

	assert.ElementsMatch(t, []string{"pod-a", "pod-b"}, shardContainers(status, "gameplay", ""))
	assert.Equal(t, []string{"pod-b"}, shardContainers(status, "gameplay", "gameplay-2"))
	assert.Equal(t, []string{"pod-c"}, shardContainers(status, "lobby", ""))
	assert.Empty(t, shardContainers(status, "nope", ""))
}

func TestShardContainers_InstanceVariants(t *testing.T) {
	t.Parallel()

	status := []worldstatus.PoolStatus{{
		ShardID: "game",
		Instances: []worldstatus.InstanceStatus{
			{Name: "game", Runtime: "pod-1"},
			{Name: "game-5", Runtime: "pod-5"},
		},
	}}

	// All of these resolve to instance "game-5".
	for _, in := range []string{"game-5", "game 5", "game5", "GAME-5", "5"} {
		assert.Equal(t, []string{"pod-5"}, shardContainers(status, "game", in), "input %q", in)
	}
	// Index-1 references resolve to the bare first instance "game".
	for _, in := range []string{"game", "game 1", "game1", "1"} {
		assert.Equal(t, []string{"pod-1"}, shardContainers(status, "game", in), "input %q", in)
	}
	// No instance → every pod of the shard; unknown instance → none.
	assert.ElementsMatch(t, []string{"pod-1", "pod-5"}, shardContainers(status, "game", ""))
	assert.Empty(t, shardContainers(status, "game", "game-9"))
}

// TestShardContainers_ScopedToShardPool guards against an instance reference resolving
// into a different shard's pool: matching must be scoped to pool.ShardId, so a
// reference naming (or index-colliding with) another shard's instance yields no
// pod for the requested shard rather than silently routing to the wrong one.
func TestShardContainers_ScopedToShardPool(t *testing.T) {
	t.Parallel()

	status := []worldstatus.PoolStatus{
		{ShardID: "game", Instances: []worldstatus.InstanceStatus{
			{Name: "game", Runtime: "pod-game"},
		}},
		{ShardID: "lobby", Instances: []worldstatus.InstanceStatus{
			{Name: "lobby", Runtime: "pod-lobby"},
		}},
		{ShardID: "game2", Instances: []worldstatus.InstanceStatus{
			{Name: "game2", Runtime: "pod-game2"},
		}},
	}

	// A sibling shard's exact name must not match through the requested shard.
	assert.Empty(t, shardContainers(status, "game", "lobby"))
	// An index that collides with another shard's name ("2" ~ "game2") must not
	// leak: shard "game" is pool size 1, so it has no instance "2".
	assert.Empty(t, shardContainers(status, "game", "2"))
	// The requested shard still resolves its own instances.
	assert.Equal(t, []string{"pod-game"}, shardContainers(status, "game", "game"))
}

// TestResolveInstanceName_UnknownReturnsError confirms a non-empty reference is
// always resolved against the running containers, so an unknown one fails instead
// of being passed through. (The empty-reference path, covered by
// TestResolveInstanceName_EmptyDefaultsToShardID, never looks anything up.)
// Docker is pointed at a dead socket so the lookup cannot accidentally succeed
// against a world the developer happens to have running.
func TestResolveInstanceName_UnknownReturnsError(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "nonexistent.sock"))

	_, err := resolveInstanceName(context.Background(), "demo", "game", "lobby")
	assert.Error(t, err)
}

// -------------------------------------------------------------------------------------------------
// get_state snapshot flattening and filter tests
// -------------------------------------------------------------------------------------------------

// noFilter is the filter produced by a get_state call with no find/match/where.
func noFilter(t *testing.T) stateFilter {
	t.Helper()

	f, err := compileStateFilter(GetStateInput{})
	require.NoError(t, err)

	return f
}

// stateDescriptors builds descriptors for the Health{HP} and Position{X} components the snapshot
// fixtures use, standing in for what a shard advertises through introspect.
func stateDescriptors(t *testing.T) componentDescriptors {
	t.Helper()

	return componentDescriptors{
		"Health":   testObjectSchema("HP", map[string]any{"type": "integer"}),
		"Position": testObjectSchema("X", map[string]any{"type": "integer"}),
	}
}

// componentBlob encodes a component value as the MessagePack bytes a snapshot payload stores.
func componentBlob(t *testing.T, descriptors componentDescriptors, name string, value int) []byte {
	t.Helper()

	field := map[string]string{"Health": "HP", "Position": "X"}[name]
	blob, err := encodeCommandPayload(descriptors[name], fmt.Sprintf("{%q: %d}", field, value))
	require.NoError(t, err)

	return blob
}

// IDs of the sample world's entities as get_state reports them: indices 7, 9 and 11, each at
// generation 1, so the generation sits in the high 32 bits as in a real world.
const (
	entity7  = "4294967303"
	entity9  = "4294967305"
	entity11 = "4294967307"
)

// sampleWorld has Health+Position entities (7, 9) and a Health-only entity (11).
func sampleWorld(t *testing.T, descriptors componentDescriptors) *cardinalv1.WorldState {
	t.Helper()

	blob := func(name string, value int) []byte { return componentBlob(t, descriptors, name, value) }

	return &cardinalv1.WorldState{
		NextId:     12,
		Components: []string{"Health", "Position"},
		Entities: []*cardinalv1.Entity{
			{Id: 1<<32 | 7, Components: []uint32{0, 1}, Payloads: [][]byte{blob("Health", 10), blob("Position", 1)}},
			{Id: 1<<32 | 9, Components: []uint32{0, 1}, Payloads: [][]byte{blob("Health", 80), blob("Position", 2)}},
			{Id: 1<<32 | 11, Components: []uint32{0}, Payloads: [][]byte{blob("Health", 55)}},
		},
	}
}

func TestFlattenWorldState_FlattensEntities(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, noFilter(t), descriptors)

	require.NoError(t, err)
	require.Len(t, got.entities, 3)
	assert.Equal(t, 3, got.total)
	assert.Equal(t, 3, got.matched)
	assert.Equal(t, entity7, got.entities[0].ID)
	assert.Equal(t, map[string]any{"HP": int64(10)}, got.entities[0].Components["Health"])
	assert.Equal(t, map[string]any{"X": int64(1)}, got.entities[0].Components["Position"])
}

func TestFlattenWorldState_LimitTruncatesButCountsStayWhole(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	got, err := flattenWorldState(sampleWorld(t, descriptors), 2, noFilter(t), descriptors)

	require.NoError(t, err)
	require.Len(t, got.entities, 2)
	// Counts describe the world and the match set, not the truncated page.
	assert.Equal(t, 3, got.total)
	assert.Equal(t, 3, got.matched)
}

func TestFlattenWorldState_EmptyWorld(t *testing.T) {
	t.Parallel()
	got, err := flattenWorldState(&cardinalv1.WorldState{}, 10, noFilter(t), stateDescriptors(t))

	require.NoError(t, err)
	assert.Empty(t, got.entities)
	assert.Equal(t, 0, got.total)
	assert.Equal(t, 0, got.matched)
}

func TestFlattenWorldState_FindContainsKeepsSupersetEntities(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	filter, err := compileStateFilter(GetStateInput{Find: []string{"Health"}})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.NoError(t, err)
	// Both archetypes carry Health, so contains keeps all three entities.
	assert.Equal(t, 3, got.matched)
	assert.Equal(t, 3, got.total)
}

func TestFlattenWorldState_FindExactRejectsExtraComponents(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	filter, err := compileStateFilter(GetStateInput{Find: []string{"Health"}, Match: matchExact})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.NoError(t, err)
	// Only the Health-only archetype qualifies; Health+Position has an extra.
	require.Len(t, got.entities, 1)
	assert.Equal(t, entity11, got.entities[0].ID)
	assert.Equal(t, 1, got.matched)
	assert.Equal(t, 3, got.total)
}

func TestFlattenWorldState_WhereFiltersOnComponentField(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	filter, err := compileStateFilter(GetStateInput{Where: "Health.HP > 50"})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.NoError(t, err)
	require.Len(t, got.entities, 2)
	assert.Equal(t, entity9, got.entities[0].ID)
	assert.Equal(t, entity11, got.entities[1].ID)
	assert.Equal(t, 2, got.matched)
	assert.Equal(t, 3, got.total)
}

func TestFlattenWorldState_WhereSkipsEntitiesMissingReadComponent(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	// Entity 11 has no Position; reading Position.X must reject it, not error on the nil lookup.
	filter, err := compileStateFilter(GetStateInput{Where: "Position.X > 0"})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.NoError(t, err)
	require.Len(t, got.entities, 2)
	assert.Equal(t, entity7, got.entities[0].ID)
	assert.Equal(t, entity9, got.entities[1].ID)
	assert.Equal(t, 2, got.matched)
	assert.Equal(t, 3, got.total)
}

func TestFlattenWorldState_WhereBareNilCheckMatchesAbsence(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	// A bare reference reads no fields, so absence stays expressible.
	filter, err := compileStateFilter(GetStateInput{Where: "Position == nil"})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.NoError(t, err)
	require.Len(t, got.entities, 1)
	assert.Equal(t, entity11, got.entities[0].ID)
	assert.Equal(t, 1, got.matched)
}

// entityIDs lists the IDs of flattened entities in order, or nil when there are none.
func entityIDs(entities []EntityState) []string {
	var ids []string
	for _, e := range entities {
		ids = append(ids, e.ID)
	}

	return ids
}

func TestFlattenWorldState_WhereGuardsAndOptionalAccessFollowTheEvaluator(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	// Entity 11 has no Position. expr reads Position.X only when the guard lets it, and Position?.X
	// is nil-safe, so 11 matches wherever the expression evaluates true for it.
	tests := []struct {
		where string
		want  []string
	}{
		{where: "Position == nil || Position.X > 0", want: []string{entity7, entity9, entity11}},
		{where: `_id == "` + entity11 + `" || Position.X > 0`, want: []string{entity7, entity9, entity11}},
		{where: "Position?.X == nil", want: []string{entity11}},
		{where: "Position != nil && Position.X > 1", want: []string{entity9}},
	}
	for _, tt := range tests {
		t.Run(tt.where, func(t *testing.T) {
			t.Parallel()

			filter, err := compileStateFilter(GetStateInput{Where: tt.where})
			require.NoError(t, err)

			got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

			require.NoError(t, err)
			assert.Equal(t, tt.want, entityIDs(got.entities))
		})
	}
}

func TestFlattenWorldState_WhereFailingOnMissingComponentDoesNotMatch(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	// Evaluation fails for an entity without the component the expression reads; that entity
	// doesn't match, and the call still succeeds.
	tests := []struct {
		where string
		want  []string
	}{
		{where: "Position?.X > 0", want: []string{entity7, entity9}}, // nil > 0 for entity 11
		{where: "Bogus.Y == 1", want: nil},                           // no entity has Bogus
	}
	for _, tt := range tests {
		t.Run(tt.where, func(t *testing.T) {
			t.Parallel()

			filter, err := compileStateFilter(GetStateInput{Where: tt.where})
			require.NoError(t, err)

			got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

			require.NoError(t, err)
			assert.Equal(t, tt.want, entityIDs(got.entities))
		})
	}
}

func TestFlattenWorldState_WhereErrorOnPresentComponentIsAnError(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	// Every entity has Health, so the failure is a bad expression, not a missing component.
	filter, err := compileStateFilter(GetStateInput{Where: `Health.HP > "x"`})
	require.NoError(t, err)

	_, err = flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "where clause")
}

// The suppression keys on the entity lacking a read component, not on which operation failed: entity
// 11 has Health but no Position, so its failing Health comparison drops it rather than erroring. The
// where description promises exactly this.
func TestFlattenWorldState_WhereErrorOnEntityMissingAReadComponentDoesNotMatch(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	filter, err := compileStateFilter(GetStateInput{
		Where: `_id == "` + entity11 + `" && (Position == nil || Position.X > 0) && Health.HP > "x"`,
	})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.NoError(t, err)
	assert.Empty(t, got.entities)
}

// Field reads are recognized by their member root, not the component it resolves to. A local alias
// is a root no entity has, so an error behind it drops every entity instead of surfacing, as the
// where description says.
func TestFlattenWorldState_WhereErrorBehindALocalAliasDoesNotMatch(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	filter, err := compileStateFilter(GetStateInput{Where: `let h = Health; h.HP > "x"`})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.NoError(t, err)
	assert.Empty(t, got.entities)
}

func TestWhereFieldReads_CollectsMemberRootsOnly(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"Health"}, whereFieldReads("Health.HP > 50"))
	assert.Equal(t, []string{"Health"}, whereFieldReads(`Health["HP"] > 50`))
	assert.Equal(t, []string{"Health", "Position"}, whereFieldReads("Health.HP > 50 && Position.X < 0"))
	assert.Empty(t, whereFieldReads("Position == nil"))
	assert.Empty(t, whereFieldReads("_id > 5"))
}

func TestFlattenWorldState_WhereCanUseEntityID(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	filter, err := compileStateFilter(GetStateInput{Where: `_id == "` + entity11 + `"`})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.NoError(t, err)
	require.Len(t, got.entities, 1)
	assert.Equal(t, entity11, got.entities[0].ID)
}

func TestFlattenWorldState_WhereAndFindCombine(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	filter, err := compileStateFilter(GetStateInput{
		Find:  []string{"Health", "Position"},
		Where: "Health.HP > 50",
	})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.NoError(t, err)
	// Entity 11 passes where but lacks Position; entity 9 passes both.
	require.Len(t, got.entities, 1)
	assert.Equal(t, entity9, got.entities[0].ID)
}

func TestFlattenWorldState_WhereNonBooleanIsAnError(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	// Compiles because the component type is unknown until an entity is in hand;
	// evaluation is where a non-boolean result gets rejected.
	filter, err := compileStateFilter(GetStateInput{Where: "Health.HP"})
	require.NoError(t, err)

	_, err = flattenWorldState(sampleWorld(t, descriptors), -1, filter, descriptors)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "where clause")
}

func TestCompileStateFilter_RejectsUnknownMatch(t *testing.T) {
	t.Parallel()

	_, err := compileStateFilter(GetStateInput{Find: []string{"Health"}, Match: "startswith"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "match must be")
}

func TestCompileStateFilter_DefaultsMatchToContains(t *testing.T) {
	t.Parallel()

	f, err := compileStateFilter(GetStateInput{Find: []string{"Health"}})

	require.NoError(t, err)
	assert.Equal(t, matchContains, f.match)
}

func TestCompileStateFilter_RejectsUnparsableWhere(t *testing.T) {
	t.Parallel()

	_, err := compileStateFilter(GetStateInput{Where: "Health.HP >"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse where clause")
}

func TestCompileStateFilter_RejectsMismatchedOperandTypes(t *testing.T) {
	t.Parallel()

	// The exact-integer overloads accept operands of any type, so this must fail the plain check.
	_, err := compileStateFilter(GetStateInput{Where: `1 < "a"`})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "mismatched types int and string")
}

func TestExactIntOperators_HandleUintOutsideIntRange(t *testing.T) {
	t.Parallel()

	// Snapshots decode to sized integers, but a plain uint can exceed int as well.
	program, err := expr.Compile("U > 0 && U != -1 && U % 2 == 1", append(exactIntOperators(), expr.AsBool())...)
	require.NoError(t, err)

	out, err := expr.Run(program, map[string]any{"U": uint(math.MaxUint)})

	require.NoError(t, err)
	assert.Equal(t, true, out)
}

func TestFlattenWorldState_RejectsComponentIndexOutsideNameTable(t *testing.T) {
	t.Parallel()

	ws := &cardinalv1.WorldState{
		Components: []string{"Health"},
		Entities:   []*cardinalv1.Entity{{Id: 1, Components: []uint32{1}, Payloads: [][]byte{nil}}},
	}

	_, err := flattenWorldState(ws, -1, noFilter(t), stateDescriptors(t))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "snapshot entity references component 1, but the name table has 1 entries")
}

func TestEntityComponents_DecodesAgainstDescriptors(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)

	got := entityComponents([]string{"Health", "Position"}, [][]byte{
		componentBlob(t, descriptors, "Health", 42),
		componentBlob(t, descriptors, "Position", 4),
	}, descriptors)

	assert.Equal(t, map[string]any{"HP": int64(42)}, got["Health"])
	assert.Equal(t, map[string]any{"X": int64(4)}, got["Position"])
}

func TestEntityComponents_SkipsMissingPayloadAndKeepsUndecodableRaw(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	// "Broken" resolves to a descriptor, so it exercises a failed decode rather than a missing type.
	descriptors["Broken"] = descriptors["Health"]
	undecodable := []byte{0xff, 0xff, 0xff} // Not a MessagePack object.

	got := entityComponents(
		// "Unknown" is registered by the world but absent from the descriptor set. "Missing" has no
		// payload at all.
		[]string{"Broken", "Unknown", "Missing"},
		[][]byte{undecodable, {0x01, 0x02}},
		descriptors,
	)

	assert.NotContains(t, got, "Missing")
	// No descriptor and a failed decode both fall back to the raw bytes.
	assert.Equal(t, undecodable, got["Broken"])
	assert.Equal(t, []byte{0x01, 0x02}, got["Unknown"])
}

func TestFlattenWorldState_WhereWithLimitStillCountsEveryMatch(t *testing.T) {
	t.Parallel()
	descriptors := stateDescriptors(t)
	// A where clause forces per-entity evaluation past the limit, so the count
	// must stay complete even though only one entity is returned.
	filter, err := compileStateFilter(GetStateInput{Where: "Health.HP > 5"})
	require.NoError(t, err)

	got, err := flattenWorldState(sampleWorld(t, descriptors), 1, filter, descriptors)

	require.NoError(t, err)
	require.Len(t, got.entities, 1)
	assert.Equal(t, 3, got.matched)
	assert.Equal(t, 3, got.total)
}

func TestFlattenWorldState_WhereEvaluatesUint64AboveMaxInt64Exactly(t *testing.T) {
	t.Parallel()

	const maxUint64 = ^uint64(0)
	// IDs of entities 1, 2 and 3 at generation 1, as get_state reports them.
	const id1, id2, id3 = "4294967297", "4294967298", "4294967299"
	// Entities 1, 2, 3 hold 42, 2^63 and MaxUint64 at the top level, in a nested map and in an array.
	// Prev is one less, since expr can't parse an integer literal above MaxInt64.
	world := &cardinalv1.WorldState{Components: []string{"Balance"}}

	for i, amount := range []uint64{42, 1 << 63, maxUint64} {
		blob, err := msgpack.Marshal(map[string]any{
			"Amount": amount, "Prev": amount - 1, "Limits": map[string]any{"Max": amount}, "History": []uint64{amount},
		})
		require.NoError(t, err)

		world.Entities = append(world.Entities, &cardinalv1.Entity{
			Id: 1<<32 | uint64(i+1), Components: []uint32{0}, Payloads: [][]byte{blob},
		})
	}

	descriptors := componentDescriptors{"Balance": testObjectSchema("Amount", map[string]any{"type": "integer"})}

	tests := []struct {
		where string
		want  []string
	}{
		{where: "Balance.Amount == 42", want: []string{id1}},
		{where: "Balance.Amount > 0", want: []string{id1, id2, id3}},
		{where: "Balance.Amount < 0", want: nil},
		{where: "Balance.Amount == -1", want: nil},
		{where: "Balance.Amount != -1", want: []string{id1, id2, id3}},
		{where: "Balance.Amount > int(_id)", want: []string{id2, id3}}, // _id is a decimal string above 2^32
		{where: "Balance.Amount == 9223372036854775807", want: nil},
		{where: "Balance.Amount > 9223372036854775807", want: []string{id2, id3}},
		{where: "Balance.Amount <= 9223372036854775807", want: []string{id1}},
		{where: "Balance.Amount == Balance.Prev", want: nil},
		{where: "Balance.Amount > Balance.Prev", want: []string{id1, id2, id3}},
		{where: "Balance.Amount - 1 == Balance.Prev", want: []string{id1, id2, id3}},
		{where: "Balance.Prev + 1 == Balance.Amount", want: []string{id1, id2, id3}},
		{where: "Balance.Amount + 1 > Balance.Amount", want: []string{id1, id2, id3}},
		{where: "Balance.Amount * 2 > Balance.Amount", want: []string{id1, id2, id3}},
		{where: "Balance.Amount % 10 == 5", want: []string{id3}},
		{where: "Balance.Amount % 10 == 8", want: []string{id2}},
		{where: "Balance.Amount in [-1]", want: nil},
		{where: "Balance.Amount in -1..1", want: nil},
		{where: "-1 in Balance.History", want: nil},
		{where: "Balance.Amount in Balance.History", want: []string{id1, id2, id3}},
		{where: "Balance.Limits.Max > 0", want: []string{id1, id2, id3}},
		{where: "Balance.History[0] > 0", want: []string{id1, id2, id3}},
	}
	for _, tt := range tests {
		t.Run(tt.where, func(t *testing.T) {
			t.Parallel()

			filter, err := compileStateFilter(GetStateInput{Where: tt.where})
			require.NoError(t, err)

			got, err := flattenWorldState(world, -1, filter, descriptors)

			require.NoError(t, err)
			assert.Equal(t, tt.want, entityIDs(got.entities))
		})
	}

	t.Run("modulo by zero is an error", func(t *testing.T) {
		t.Parallel()

		filter, err := compileStateFilter(GetStateInput{Where: `_id == "` + id3 + `" && Balance.Amount % 0 == 0`})
		require.NoError(t, err)

		_, err = flattenWorldState(world, -1, filter, descriptors)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "divide by zero")
	})

	t.Run("matches return the exact uint64", func(t *testing.T) {
		t.Parallel()

		filter, err := compileStateFilter(GetStateInput{Where: `_id == "` + id3 + `" && Balance.Amount > 0`})
		require.NoError(t, err)

		got, err := flattenWorldState(world, -1, filter, descriptors)

		require.NoError(t, err)
		require.Len(t, got.entities, 1)
		assert.Equal(t, map[string]any{
			"Amount": maxUint64, "Prev": maxUint64 - 1,
			"Limits": map[string]any{"Max": maxUint64}, "History": []any{maxUint64},
		}, got.entities[0].Components["Balance"])
	})
}

// -------------------------------------------------------------------------------------------------
// debug_control handler tests
// -------------------------------------------------------------------------------------------------

func TestDebugControlHandler_MissingShardID(t *testing.T) {
	t.Parallel()

	_, err := debugControlHandler(context.Background(), mcp.CallToolRequest{}, DebugControlInput{
		Operation: debugOpPause,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shard_id is required")
}

func TestDebugControlHandler_InvalidOperation(t *testing.T) {
	t.Parallel()

	_, err := debugControlHandler(context.Background(), mcp.CallToolRequest{}, DebugControlInput{
		ShardID:   "game",
		Operation: "halt",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "operation must be one of pause, resume, step, reset")
}

// An empty operation is rejected before any shard round-trip, alongside the
// other invalid values.
func TestDebugControlHandler_EmptyOperation(t *testing.T) {
	t.Parallel()

	_, err := debugControlHandler(context.Background(), mcp.CallToolRequest{}, DebugControlInput{
		ShardID: "game",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "operation must be one of")
}

func TestDebugStatusMessage(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "paused at tick 42", debugStatusMessage(debugOpPause, 42))
	assert.Equal(t, "stepped to tick 43", debugStatusMessage(debugOpStep, 43))
	assert.Equal(t, "resumed", debugStatusMessage(debugOpResume, 0))
	assert.Equal(t, "reset to pre-tick-0 state", debugStatusMessage(debugOpReset, 0))
}

// -------------------------------------------------------------------------------------------------
// reload handler tests
// -------------------------------------------------------------------------------------------------

// An empty world_path is rejected before any Docker work, so the tool
// can never tear a world down without a source tree to rebuild from.
func TestReloadHandler_EmptyWorldPath(t *testing.T) {
	t.Parallel()

	_, err := reloadHandler(context.Background(), mcp.CallToolRequest{}, ReloadInput{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "world_path is required")
}

// requireRunning is the running-world guard the MCP reload handler shares with
// `world reload`. It takes the (running, err) pair IsRunning returns so the
// decision is testable without a Docker daemon, and produces the CLI's exact
// refusal so an MCP agent gets the same actionable message.

func TestRequireRunning_RunningWorldPasses(t *testing.T) {
	t.Parallel()
	assert.NoError(t, requireRunning(true, nil))
}

func TestRequireRunning_StoppedWorldRefused(t *testing.T) {
	t.Parallel()

	err := requireRunning(false, nil)
	require.Error(t, err)
	assert.Equal(t, "world is not running — start it with `world start`", err.Error())
}

func TestRequireRunning_DaemonErrorIsWrapped(t *testing.T) {
	t.Parallel()

	cause := eris.New("cannot connect to docker endpoint")
	err := requireRunning(false, cause)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "check world state")
	assert.ErrorIs(t, err, cause, "the underlying daemon error must be reachable via errors.Is/eris.Is")
}

// deployShardsFromConfig emits one Deploy entry per logical shard ID, deduping the
// pool replicas that share an ID.
func TestDeployShardsFromConfig_DedupesByID(t *testing.T) {
	t.Parallel()

	cfg := &service.Config{
		Project: "acme-demo",
		WorldToml: worldtoml.Config{
			Shards: []worldtoml.Shard{{ID: "game"}, {ID: "game"}, {ID: "lobby"}},
		},
	}
	shards := deployShardsFromConfig(cfg, "")
	require.Len(t, shards, 2)
	assert.Equal(t, "game", shards[0].ID)
	assert.Equal(t, "lobby", shards[1].ID)
}

// A shard_id narrows the Deploy payload to that pool; an empty one includes all.
func TestDeployShardsFromConfig_FiltersByShardID(t *testing.T) {
	t.Parallel()

	cfg := &service.Config{
		Project: "acme-demo",
		WorldToml: worldtoml.Config{
			Shards: []worldtoml.Shard{{ID: "game"}, {ID: "game"}, {ID: "lobby"}},
		},
	}
	shards := deployShardsFromConfig(cfg, "lobby")
	require.Len(t, shards, 1)
	assert.Equal(t, "lobby", shards[0].ID)

	assert.Empty(t, deployShardsFromConfig(cfg, "nope"))
}

// fakeReloadRuntime is a reloadRuntime stand-in for unit-testing reloadShards
// without a Docker daemon. It records the ordered sequence of calls (undeploy,
// per-instance purge, deploy, readiness wait) so a test can assert both the
// wait scope and that purge wipes both replicas before the redeploy.
type fakeReloadRuntime struct {
	events       []string
	waitReady    int
	waitExpected int
}

func (*fakeReloadRuntime) CheckLayout(context.Context) error { return nil }
func (f *fakeReloadRuntime) UndeployShard(_ context.Context, shardID string) error {
	f.events = append(f.events, "undeploy:"+shardID)
	return nil
}
func (f *fakeReloadRuntime) PurgeShardState(_ context.Context, instanceID string) error {
	f.events = append(f.events, "purge:"+instanceID)
	return nil
}
func (*fakeReloadRuntime) PruneOrphanedShards(context.Context) error { return nil }
func (f *fakeReloadRuntime) Deploy(_ context.Context, opts local.DeployOpts) error {
	for _, s := range opts.Shards {
		f.events = append(f.events, "deploy:"+s.ID)
	}

	return nil
}
func (f *fakeReloadRuntime) WaitForShardsReady(_ context.Context, instanceIDs []string, _ func(int, int)) (int, int) {
	f.events = append(f.events, "wait:"+strings.Join(instanceIDs, ","))
	return f.waitReady, f.waitExpected
}

// TestReloadShards_WaitScopeMatchesDeployScopeAndPurgeWipesAllReplicas is the
// MCP reload regression guard. reloadShards must wait on every instance of the
// deployed pools (both game replicas, not just one), exclude unrelated pools
// (lobby), and — with purge — wipe both replicas' state before redeploying.
func TestReloadShards_WaitScopeMatchesDeployScopeAndPurgeWipesAllReplicas(t *testing.T) {
	t.Parallel()

	cfg := worldtoml.Config{
		Project: "demo",
		Shards: []worldtoml.Shard{
			{ID: "game", InstanceID: "game"},
			{ID: "game", InstanceID: "game-2"},
			{ID: "lobby", InstanceID: "lobby"},
		},
	}
	deployOpts := local.DeployOpts{Shards: []local.DeployShard{{ID: "game"}}}
	wantWait := cfg.PoolInstances(deployOpts.ShardIDs())
	require.Equal(t, []string{"game", "game-2"}, wantWait, "sanity: deployed pool expands to both replicas")

	t.Run("Purge", func(t *testing.T) {
		t.Parallel()

		fake := &fakeReloadRuntime{waitReady: 2, waitExpected: 2}
		require.NoError(t, reloadShards(context.Background(), fake, cfg, deployOpts, true))
		// The full ordered event sequence: undeploy the live shard, wipe both
		// replicas' state, deploy, then wait on both replicas. Asserting the whole
		// sequence pins undeploy-before-wipe and excludes an unrelated pool
		// (lobby) — an extra event or a reordered step fails the regression.
		assert.Equal(t, []string{
			"undeploy:game",
			"purge:game",
			"purge:game-2",
			"deploy:game",
			"wait:" + strings.Join(wantWait, ","),
		}, fake.events)
	})

	t.Run("NoPurge", func(t *testing.T) {
		t.Parallel()

		fake := &fakeReloadRuntime{waitReady: 2, waitExpected: 2}
		require.NoError(t, reloadShards(context.Background(), fake, cfg, deployOpts, false))
		// Without purge, no undeploy or state wipe is recorded, and the wait
		// still covers both replicas.
		assert.Equal(t, []string{
			"deploy:game",
			"wait:" + strings.Join(wantWait, ","),
		}, fake.events)
	})

	t.Run("Shortfall", func(t *testing.T) {
		t.Parallel()

		fake := &fakeReloadRuntime{waitReady: 1, waitExpected: 2}
		err := reloadShards(context.Background(), fake, cfg, deployOpts, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "only 1/2 shard instances came back up")
	})
}

// -------------------------------------------------------------------------------------------------
// world_lifecycle handler tests
// -------------------------------------------------------------------------------------------------

func TestWorldLifecycleHandler_InvalidOperation(t *testing.T) {
	t.Parallel()

	_, err := worldLifecycleHandler(
		context.Background(),
		mcp.CallToolRequest{},
		WorldLifecycleInput{Operation: "restart"},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "operation must be one of start, stop, purge")
}

func TestWorldLifecycleHandler_EmptyOperation(t *testing.T) {
	t.Parallel()

	_, err := worldLifecycleHandler(context.Background(), mcp.CallToolRequest{}, WorldLifecycleInput{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "operation must be one of")
}

// purge only combines with start: the purge op already deletes the world and
// stop deliberately preserves state, so either pairing is rejected rather than
// silently ignored.
func TestWorldLifecycleHandler_PurgeOnlyValidWithStart(t *testing.T) {
	t.Parallel()

	for _, op := range []string{lifecycleOpStop, lifecycleOpPurge} {
		_, err := worldLifecycleHandler(context.Background(), mcp.CallToolRequest{}, WorldLifecycleInput{
			Operation: op,
			Purge:     true,
		})
		require.Error(t, err, op)
		assert.Contains(t, err.Error(), "purge is only valid with 'start'", op)
	}
}

// start compiles and deploys a world, so it needs a source tree; the check runs
// before any Docker work.
func TestWorldLifecycleHandler_StartRequiresWorldPath(t *testing.T) {
	t.Parallel()

	_, err := worldLifecycleHandler(context.Background(), mcp.CallToolRequest{}, WorldLifecycleInput{
		Operation: lifecycleOpStart,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "world_path is required")
}

// The handler falls back to the working directory's world.toml, so an agent running
// anywhere else has to pass project. additionalProperties is false, which makes an
// unpublished parameter unusable rather than merely undocumented.
func TestDescribeWorld_PublishesProjectInItsInputSchema(t *testing.T) {
	t.Parallel()

	srv := server.NewMCPServer("test", "0")
	registerDescribeWorldTool(srv)

	tool := srv.GetTool("describe_world")
	require.NotNil(t, tool)
	published, err := json.Marshal(tool.Tool)
	require.NoError(t, err, "tools/list must be able to serialize the tool")

	var listed struct {
		InputSchema struct {
			Type                 string                     `json:"type"`
			AdditionalProperties bool                       `json:"additionalProperties"`
			Properties           map[string]json.RawMessage `json:"properties"`
		} `json:"inputSchema"`
	}
	require.NoError(t, json.Unmarshal(published, &listed))
	assert.Equal(t, "object", listed.InputSchema.Type)
	assert.False(t, listed.InputSchema.AdditionalProperties)
	assert.Contains(t, listed.InputSchema.Properties, "project",
		"project is the only way to describe a world from outside its directory")
}

// shard_url is caller-supplied, so the Argus token must never follow it off this
// machine: a prompt-injected agent could otherwise name a host and be handed the
// user's credential.
func TestDevAuthInterceptor_TokenNeverLeavesLocalhost(t *testing.T) {
	t.Setenv(argusTokenEnv, "secret-token")

	local := []string{
		"http://localhost:8080/argus/demo/game",
		"http://127.0.0.1:8081",
		"http://[::1]:8080",
	}
	for _, target := range local {
		h := http.Header{}
		(&devAuthInterceptor{playerID: "mcp-dev-player", target: target}).setAuthHeader(h)
		assert.Equal(t, "Bearer secret-token", h.Get("Authorization"), target)
	}

	remote := []string{
		"https://attacker.example/argus/demo/game",
		"http://169.254.169.254/latest/meta-data",
		"http://localhost.attacker.example",
		"not a url at all",
		"",
	}
	for _, target := range remote {
		h := http.Header{}
		(&devAuthInterceptor{playerID: "mcp-dev-player", target: target}).setAuthHeader(h)
		assert.Empty(t, h.Get("Authorization"), "token must not be sent to %q", target)
		assert.Equal(t, "mcp-dev-player", h.Get(devPlayerIDHeader), target)
	}
}

func TestDevAuthInterceptor_NoTokenUsesDevHeader(t *testing.T) {
	t.Setenv(argusTokenEnv, "")

	h := http.Header{}
	(&devAuthInterceptor{playerID: "mcp-dev-player", target: "http://localhost:8080"}).setAuthHeader(h)
	assert.Empty(t, h.Get("Authorization"))
	assert.Equal(t, "mcp-dev-player", h.Get(devPlayerIDHeader))
}

// TestResolveShardTarget_PinnedURL checks the address a request carries: the shard's project and
// instance, which the shard compares against its own address. No organization, no region.
func TestResolveShardTarget_PinnedURL(t *testing.T) {
	t.Parallel()

	target, err := resolveShardTarget(context.Background(), "game", "game-2", "http://custom:9999", "rampage")
	require.NoError(t, err)
	assert.Equal(t, "http://custom:9999", target.shardURL)
	assert.Equal(t, "rampage.game-2", micro.String(target.address))
}

// The MCP transport decodes JSON numbers as float64 before BindArguments runs, which rounds
// large integers. A string payload survives transport decoding and MessagePack encoding intact.
func TestSendCommandInput_BindArguments_PreservesLargeInt64Payload(t *testing.T) {
	t.Parallel()

	const payloadJSON = `{"ID": 9223372036854775807}` // math.MaxInt64

	frame, err := json.Marshal(map[string]any{
		"params": map[string]any{
			"arguments": map[string]any{
				"shard_id":     "game",
				"command_name": "create-player",
				"payload":      payloadJSON,
			},
		},
	})
	require.NoError(t, err)

	var req mcp.CallToolRequest
	require.NoError(t, json.Unmarshal(frame, &req))

	var in SendCommandInput
	require.NoError(t, req.BindArguments(&in))
	assert.JSONEq(t, payloadJSON, in.Payload, "payload string must survive mcp-go transport intact")

	md := testObjectSchema("ID", map[string]any{"type": "integer"})

	require.NoError(t, in.validate()) // Validation leaves this nonempty payload unchanged.

	wire, err := encodeCommandPayload(md, in.Payload)
	require.NoError(t, err)
	decoded, err := decodeMessage(wire)
	require.NoError(t, err)
	assert.Equal(t, int64(9223372036854775807), decoded["ID"], "MaxInt64 must encode to the wire bit-for-bit exact")
}

// mcp-go runs tool calls in parallel; calls on one project must not overlap, or a reload
// rewrites the runtime's config under a status read. Other projects are not held up.
func TestWorldsLockSerializesPerProject(t *testing.T) {
	w := &worlds{locks: map[string]*sync.Mutex{}}

	var (
		inside, overlaps int32
		wg               sync.WaitGroup
	)
	for range 8 {
		wg.Go(func() {
			release := w.lock("game")
			defer release()

			if n := atomic.AddInt32(&inside, 1); n != 1 {
				atomic.AddInt32(&overlaps, 1)
			}

			time.Sleep(time.Millisecond)
			atomic.AddInt32(&inside, -1)
		})
	}

	other := w.lock("other")

	wg.Wait()
	other()

	if overlaps != 0 {
		t.Fatalf("%d tool calls overlapped on one project", overlaps)
	}
}

// stopEdge must release the cached runtime's recorded edge ownership, restoring
// CheckLayout's reload guard. While the MCP process serves the edge, CheckLayout
// short-circuits (this process owns the routes); after stopEdge it must resume
// guarding — which, against a dead Docker socket, surfaces as an error rather than
// the nil a stale servesEdge=true would keep returning. The cached runtime stays,
// so a later MCP start re-binds the edge quickly.
func TestStopEdge_ReleasesEdgeOwnershipOfCachedRuntime(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///nonexistent/docker.sock")

	cfg := &service.Config{Project: "demo-edge", WorldToml: worldtoml.Config{Project: "demo-edge"}}
	dc, err := docker.NewClient(cfg, &docker.ClientOptions{Logger: slog.Default()})
	require.NoError(t, err)

	defer dc.Close()

	rt := local.New(dc, cfg)

	w := &worlds{
		runtimes: map[string]*local.Runtime{"demo-edge": rt},
		edges:    map[string]*edgeRun{},
		locks:    map[string]*sync.Mutex{},
	}

	// Bind a free port instead of the real EdgeAddr: a developer's running world
	// may already hold 8080, and skipping there would silently drop the only
	// end-to-end coverage of stopEdge. SetEdgeAddr keeps the full serveEdge path.
	rt.SetEdgeAddr("127.0.0.1:0")

	if err := w.serveEdge(rt); err != nil {
		t.Fatalf("serveEdge: %v", err)
	}

	t.Cleanup(func() { w.stopEdge("demo-edge") })

	// While this process owns the edge, CheckLayout is a no-op (it refreshes its own
	// routes), even though the Docker socket is dead.
	require.NoError(t, rt.CheckLayout(context.Background()),
		"serving edge: CheckLayout must short-circuit")
	assert.Contains(t, w.edges, "demo-edge", "edge registered while serving")

	// stopEdge tears the edge down and must release ownership on the cached runtime.
	w.stopEdge("demo-edge")

	assert.NotContains(t, w.edges, "demo-edge", "edge entry removed by stopEdge")
	_, stillCached := w.runtimes["demo-edge"]
	assert.True(t, stillCached, "cached runtime must survive stopEdge for a fast restart")

	// The released runtime must now guard: CheckLayout lists containers, which fails
	// against the dead socket — the regression. With the bug, servesEdge stays true
	// and this returns nil, letting a later reload misroute silently.
	assert.Error(t, rt.CheckLayout(context.Background()),
		"after stopEdge: CheckLayout must resume guarding (no longer short-circuits)")
}

// A second stopEdge on a project whose edge was already torn down is a harmless
// no-op: it neither panics nor re-arms the guard, so concurrent or repeated stops
// (stop then purge, for example) are safe.
func TestStopEdge_IdempotentWhenNoEdgeServed(t *testing.T) {
	w := &worlds{
		runtimes: map[string]*local.Runtime{},
		edges:    map[string]*edgeRun{},
		locks:    map[string]*sync.Mutex{},
	}
	w.stopEdge("never-started") // no edge entry → no-op
	w.stopEdge("never-started") // still nothing → no-op
	assert.NotContains(t, w.edges, "never-started")
}
