package worldtoml_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"

	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()

	orig := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)

	os.Stderr = w //nolint:reassign // capture stderr warning output

	defer func() {
		os.Stderr = orig //nolint:reassign // restore stderr
		_ = r.Close()
	}()

	func() {
		defer func() { _ = w.Close() }()

		fn()
	}()

	buf, err := io.ReadAll(r)
	require.NoError(t, err)

	return string(buf)
}

func TestLoad_ParsesSampleConfig(t *testing.T) {
	t.Parallel()

	const sample = `# The user's forge organization.
	organization = "argus"

	# The project name.
	project = "example"

	# The shard ID injected into the container.
	[[shards]]
	id = "matchmaking"

	# Optional log level to override.
	[[shards]]
	id = "chat"
	log_level = "warn"

	# Optional path override.
	[[shards]]
	id = "game"
	path = "shards/example/"
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err, "Load should parse sample TOML without error.")

	require.Equal(t, "argus", cfg.Organization)
	require.Equal(t, "example", cfg.Project)
	require.Len(t, cfg.Shards, 3)

	// First shard: matchmaking.
	require.Equal(t, "matchmaking", cfg.Shards[0].ID)
	require.Equal(t, "info", cfg.Shards[0].LogLevel)
	require.Equal(t, "shards/matchmaking/", cfg.Shards[0].Path)

	// Second shard: chat with warn log level.
	require.Equal(t, "chat", cfg.Shards[1].ID)
	require.Equal(t, "warn", cfg.Shards[1].LogLevel)
	require.Equal(t, "shards/chat/", cfg.Shards[1].Path)

	// Third shard: game with path override.
	require.Equal(t, "game", cfg.Shards[2].ID)
	require.Equal(t, "info", cfg.Shards[2].LogLevel)
	require.Equal(t, "shards/example/", cfg.Shards[2].Path)
}

// Not parallel: captures [os.Stderr] to verify Load does not print directly and
// instead returns UnknownKeys for command boundaries to emit once via WarnUnknownKeys.
func TestLoad_UnknownKeys_Ignored(t *testing.T) {
	const sampleWithUnknown = `
    organization = "argus"
    project = "example"
    unknown = 123
    [[shards]]
    id = "s1"
    `

	var (
		cfg worldtoml.Config
		err error
	)

	stderr := captureStderr(t, func() {
		cfg, err = worldtoml.Load(strings.NewReader(sampleWithUnknown))
	})
	require.NoError(t, err)
	require.Equal(t, "argus", cfg.Organization)
	require.Equal(t, "example", cfg.Project)
	require.Len(t, cfg.Shards, 1)
	require.Equal(t, "s1", cfg.Shards[0].ID)
	assert.Empty(t, stderr, "Load must not write warnings directly to stderr")
	assert.Equal(t, []string{"unknown"}, cfg.UnknownKeys)

	var warnBuf bytes.Buffer
	worldtoml.WarnUnknownKeys(&warnBuf, cfg.UnknownKeys)
	assert.Equal(t, "warning: world.toml ignored unknown keys: unknown\n", warnBuf.String())

	const sampleClean = `
    organization = "argus"
    project = "example"
    [[shards]]
    id = "s1"
    `

	cleanStderr := captureStderr(t, func() {
		cfg, err = worldtoml.Load(strings.NewReader(sampleClean))
	})
	require.NoError(t, err)
	assert.Empty(t, cleanStderr)
	assert.Empty(t, cfg.UnknownKeys)

	warnBuf.Reset()
	worldtoml.WarnUnknownKeys(&warnBuf, cfg.UnknownKeys)
	assert.Empty(t, warnBuf.String())
}

func TestLoad_MissingOrganization_ReturnsError(t *testing.T) {
	t.Parallel()

	const missingTopLevel = `
	[[shards]]
	id = "s1"
	`

	_, err := worldtoml.Load(strings.NewReader(missingTopLevel))
	require.Error(t, err)
	// Organization is checked first, so we get that error when both are missing
	require.Contains(t, err.Error(), "world.toml is missing an Organization")
}

func TestLoad_MissingOnlyProject_ReturnsError(t *testing.T) {
	t.Parallel()

	const missingProject = `
	organization = "argus"
	[[shards]]
	id = "s1"
	`

	_, err := worldtoml.Load(strings.NewReader(missingProject))
	require.Error(t, err)
	require.Contains(t, err.Error(), "world.toml is missing an Project")
	require.NotContains(t, err.Error(), "organization, project")
}

func TestLoad_NoShards_ReturnsError(t *testing.T) {
	t.Parallel()

	const noShards = `
	organization = "argus"
	project = "example"
	`

	_, err := worldtoml.Load(strings.NewReader(noShards))
	require.Error(t, err)
	require.Contains(t, err.Error(), "at least one shard is required")
}

func TestLoad_ShardsMissingID_ReturnsError(t *testing.T) {
	t.Parallel()

	const shardMissingID = `
	organization = "argus"
	project = "example"
	[[shards]]
	log_level = "info"
	`

	_, err := worldtoml.Load(strings.NewReader(shardMissingID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "shards[0].id is required")
}

func TestLoadFile_ParsesSampleConfig(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "matchmaking"
	[[shards]]
	id = "chat"
	log_level = "warn"
	[[shards]]
	id = "game"
	path = "shards/example/"
	`

	tmpDir := t.TempDir()
	path := tmpDir + "/config.toml"

	// Write the sample to a temp file.
	if err := os.WriteFile(path, []byte(sample), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}

	cfg, err := worldtoml.LoadFile(path)
	require.NoError(t, err)
	require.Equal(t, "argus", cfg.Organization)
	require.Equal(t, "example", cfg.Project)
	require.Len(t, cfg.Shards, 3)
}

func TestLoad_DuplicateShardID_ReturnsErrorWithIndex(t *testing.T) {
	t.Parallel()

	const dup = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "s1"
	[[shards]]
	id = "s1"
	`

	_, err := worldtoml.Load(strings.NewReader(dup))
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate shard id \"s1\" at index 1")
}

func TestLoad_OrganizationWithSpaces_SpacesRemoved(t *testing.T) {
	t.Parallel()

	const configWithSpaces = `
	organization = "argus labs"
	project = "example"
	[[shards]]
	id = "s1"
	`

	cfg, err := worldtoml.Load(strings.NewReader(configWithSpaces))
	require.NoError(t, err)
	require.Equal(t, "arguslabs", cfg.Organization)
}

func TestLoad_ProjectWithSpecialCharacters_ReturnsError(t *testing.T) {
	t.Parallel()

	const configWithSpecialChars = `
	organization = "argus"
	project = "example@#$"
	[[shards]]
	id = "s1"
	`

	_, err := worldtoml.Load(strings.NewReader(configWithSpecialChars))
	require.Error(t, err)
	require.Contains(t, err.Error(), "project contains invalid characters")
}

func TestLoad_ShardIDWithSpaces_SpacesRemoved(t *testing.T) {
	t.Parallel()

	const configWithShardSpaces = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "shard 1"
	`

	cfg, err := worldtoml.Load(strings.NewReader(configWithShardSpaces))
	require.NoError(t, err)
	require.Equal(t, "shard1", cfg.Shards[0].ID)
}

func TestLoad_ValidConfigWithSpaces_SpacesRemoved(t *testing.T) {
	t.Parallel()

	const configWithSpaces = `
	organization = "argus labs"
	project = "example game"
	[[shards]]
	id = "shard 1"
	`

	cfg, err := worldtoml.Load(strings.NewReader(configWithSpaces))
	require.NoError(t, err)
	require.Equal(t, "arguslabs", cfg.Organization)
	require.Equal(t, "examplegame", cfg.Project)
	require.Equal(t, "shard1", cfg.Shards[0].ID)
}

func TestLoad_EmptyOrganizationAfterNormalization_ReturnsError(t *testing.T) {
	t.Parallel()

	const configWithEmptyOrg = `
	organization = "   "
	project = "example"
	[[shards]]
	id = "s1"
	`

	_, err := worldtoml.Load(strings.NewReader(configWithEmptyOrg))
	require.Error(t, err)
	require.Contains(t, err.Error(), "organization cannot be empty after removing spaces")
}

func TestLoad_EmptyProjectAfterNormalization_ReturnsError(t *testing.T) {
	t.Parallel()

	const configWithEmptyProject = `
	organization = "argus"
	project = "!@#$%^&*()"
	[[shards]]
	id = "s1"
	`

	_, err := worldtoml.Load(strings.NewReader(configWithEmptyProject))
	require.Error(t, err)
	require.Contains(t, err.Error(), "project contains invalid characters")
}

func TestLoad_EmptyShardIDAfterNormalization_ReturnsError(t *testing.T) {
	t.Parallel()

	const configWithEmptyShard = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "   "
	`

	_, err := worldtoml.Load(strings.NewReader(configWithEmptyShard))
	require.Error(t, err)
	require.Contains(t, err.Error(), "shardID cannot be empty after removing spaces")
}

func TestLoad_PoolSizeDefaultsToOne_NoExpansion(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Shards, 1)
	require.Equal(t, "game", cfg.Shards[0].ID)
	require.Equal(t, 1, cfg.Shards[0].PoolSize)
}

func TestLoad_PoolSizeExpandsIntoNumberedReplicas(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	pool_size = 3
	[[shards]]
	id = "chat"
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Shards, 4)

	require.Equal(t, "game", cfg.Shards[0].ID)
	require.Equal(t, "game", cfg.Shards[1].ID)
	require.Equal(t, "game", cfg.Shards[2].ID)
	require.Equal(t, "chat", cfg.Shards[3].ID)
	require.Equal(t, "game", cfg.Shards[0].InstanceID)
	require.Equal(t, "game-2", cfg.Shards[1].InstanceID)
	require.Equal(t, "game-3", cfg.Shards[2].InstanceID)
	require.Equal(t, "chat", cfg.Shards[3].InstanceID)

	// All replicas of "game" share the same source path.
	require.Equal(t, "shards/game/", cfg.Shards[0].Path)
	require.Equal(t, "shards/game/", cfg.Shards[1].Path)
	require.Equal(t, "shards/game/", cfg.Shards[2].Path)

	// Each expanded entry collapses to a single instance.
	for i := range cfg.Shards {
		require.Equal(t, 1, cfg.Shards[i].PoolSize, "shard %d", i)
	}
}

func TestLoad_PoolSizeExpansionInheritsLogLevelAndOTEL(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	pool_size = 2
	log_level = "warn"
	enable_otel = true
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Shards, 2)

	for _, s := range cfg.Shards {
		require.Equal(t, "warn", s.LogLevel)
		require.True(t, s.EnableOTEL)
	}
}

func TestLoad_PoolSizeExpansionCollidesWithExplicitID_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	pool_size = 2
	[[shards]]
	id = "game-2"
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	// Error should name both the colliding ID and the two source shards.
	require.Contains(t, err.Error(), `"game-2"`)
	require.Contains(t, err.Error(), `"game"`)
	require.Contains(t, err.Error(), "pool_size")
}

func TestLoad_PoolSizeExplicitZero_DefaultsToOne(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	pool_size = 0
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Shards, 1)
	require.Equal(t, "game", cfg.Shards[0].ID)
	require.Equal(t, 1, cfg.Shards[0].PoolSize)
}

func TestLoad_NegativePoolSize_DefaultsToOne(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	pool_size = -1
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Shards, 1)
	require.Equal(t, "game", cfg.Shards[0].ID)
	require.Equal(t, 1, cfg.Shards[0].PoolSize)
}

// TestLoad_HugePoolSize_ReturnsError reproduces the reported OOM: a mistyped
// pool_size (e.g. an extra-zero typo like 100000000000) used to reach expandPools
// and fatal-crash the process with "runtime: out of memory" inside
// make([]Shard, 0, total). The upper bound in validate now rejects it with a
// normal config error naming the field before any allocation happens.
func TestLoad_HugePoolSize_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	pool_size = 100000000000
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	// The error must name the offending field and shard so the user can fix it,
	// mirroring the tick_rate / resources validation messages.
	require.Contains(t, err.Error(), "shards[0]")
	require.Contains(t, err.Error(), "game")
	require.Contains(t, err.Error(), "pool_size")
	require.Contains(t, err.Error(), "100000000000")
	require.Contains(t, err.Error(), "exceeds maximum")
}

// TestLoad_PoolSizeAboveMax_ReturnsError checks one above the per-shard cap, so
// it exercises the exact boundary the > comparison turns on (an accidental >=
// would also wrongly reject pool_size == maxShardPoolSize, covered below).
func TestLoad_PoolSizeAboveMax_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	pool_size = 101
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "shards[0] (game) pool_size 101 exceeds maximum of 100")
}

// TestLoad_PoolSizeAtMax_Allowed is the boundary test for the upper bound: a
// pool_size exactly at the cap (100) is valid and must expand normally. An
// accidental >= in the comparison would wrongly reject this. Mirrors the
// TestLoad_LimitsEqualRequests_Allowed boundary style.
func TestLoad_PoolSizeAtMax_Allowed(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	pool_size = 100
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Shards, 100)
	require.Equal(t, "game", cfg.Shards[0].InstanceID)
	require.Equal(t, "game-2", cfg.Shards[1].InstanceID)
	require.Equal(t, "game-100", cfg.Shards[99].InstanceID)

	for i := range cfg.Shards {
		require.Equal(t, 1, cfg.Shards[i].PoolSize, "shard %d", i)
	}
}

// TestLoad_TotalPoolSizeAboveMax_ReturnsError exercises expandPools' total
// guard: each shard's pool_size is at or below the per-shard cap, so the
// per-shard check passes, but their sum exceeds the total instance cap and
// expandPools rejects it before pre-allocating. 11 shards at the per-shard max
// (100) -> total 1100 > 1024.
func TestLoad_TotalPoolSizeAboveMax_ReturnsError(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	b.WriteString("organization = \"argus\"\nproject = \"example\"\n")

	for i := range 11 {
		fmt.Fprintf(&b, "[[shards]]\nid = \"s%d\"\npool_size = 100\n", i)
	}

	_, err := worldtoml.Load(strings.NewReader(b.String()))
	require.Error(t, err)
	require.Contains(t, err.Error(), "total expanded shard instances 1100 exceeds maximum of 1024")
	require.Contains(t, err.Error(), "reduce pool_size across shards")
	// It must be the total error, not a per-shard error.
	require.NotContains(t, err.Error(), "pool_size 100 exceeds maximum")
}

func TestLoad_ShardIDWithSpecialCharacters_ReturnsError(t *testing.T) {
	t.Parallel()

	const configWithShardSpecialChars = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "shard@#$"
	`

	_, err := worldtoml.Load(strings.NewReader(configWithShardSpecialChars))
	require.Error(t, err)
	require.Contains(t, err.Error(), "shardID contains invalid characters")
}

func TestLoad_ParsesTickRateModeAndResources(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	tick_rate = 20
	mode = "LEADER"
	resources = { requests = { cpu = 250, memory = 256 }, limits = { cpu = 1000, memory = 1024 } }

	[[shards]]
	id = "meta"
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Shards, 2)

	gameplay := cfg.Shards[0]
	require.Equal(t, "gameplay", gameplay.ID)
	require.Equal(t, int32(20), gameplay.TickRate)
	require.Equal(t, "LEADER", gameplay.Mode)
	require.NotNil(t, gameplay.Resources)
	require.Equal(t, int32(250), gameplay.Resources.Requests.CPU)
	require.Equal(t, int32(256), gameplay.Resources.Requests.Memory)
	require.Equal(t, int32(1000), gameplay.Resources.Limits.CPU)
	require.Equal(t, int32(1024), gameplay.Resources.Limits.Memory)

	// Second shard omits all of the new fields — defaults apply.
	meta := cfg.Shards[1]
	require.Equal(t, "meta", meta.ID)
	require.Equal(t, int32(0), meta.TickRate)
	require.Empty(t, meta.Mode)
	require.Nil(t, meta.Resources)
}

func TestLoad_PoolExpansionInheritsK8sFields(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	pool_size = 3
	tick_rate = 20
	mode = "LEADER"
	resources = { requests = { cpu = 250, memory = 256 }, limits = { cpu = 1000, memory = 1024 } }
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Shards, 3)

	for i, s := range cfg.Shards {
		require.Equal(t, int32(20), s.TickRate, "shard %d", i)
		require.Equal(t, "LEADER", s.Mode, "shard %d", i)
		require.NotNil(t, s.Resources, "shard %d", i)
		require.Equal(t, int32(250), s.Resources.Requests.CPU, "shard %d", i)
		require.Equal(t, int32(1024), s.Resources.Limits.Memory, "shard %d", i)
	}
}

func TestLoad_NegativeTickRate_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	tick_rate = -1
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "tick_rate must be non-negative")
}

// A tick rate whose tick would be shorter than a nanosecond is refused, as the shard's host
// refuses it at boot (review F14); the greatest one with an interval is taken.
func TestLoad_TickRateWithNoInterval_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	tick_rate = %d
	`

	cfg, err := worldtoml.Load(strings.NewReader(fmt.Sprintf(sample, world.MaxTickRate)))
	require.NoError(t, err)
	require.Equal(t, int32(world.MaxTickRate), cfg.Shards[0].TickRate)

	_, err = worldtoml.Load(strings.NewReader(fmt.Sprintf(sample, world.MaxTickRate+1)))
	require.ErrorIs(t, err, world.ErrInvalidTickRate)
	require.ErrorContains(t, err, "shards[0].tick_rate")
}

func TestLoad_NegativeResourceRequest_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	resources = { requests = { cpu = -1, memory = 256 }, limits = { cpu = 1000, memory = 1024 } }
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "resources.requests.cpu and .memory must each be >= 1")
}

func TestLoad_NegativeResourceLimit_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	resources = { requests = { cpu = 250, memory = 256 }, limits = { cpu = 1000, memory = -1 } }
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "resources.limits.cpu and .memory must each be >= 1")
}

func TestLoad_LimitBelowRequest_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	resources = { requests = { cpu = 1000, memory = 256 }, limits = { cpu = 250, memory = 1024 } }
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "limits.cpu (250) must be >= requests.cpu (1000)")
}

func TestLoad_MemoryLimitBelowRequest_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	resources = { requests = { cpu = 250, memory = 2048 }, limits = { cpu = 1000, memory = 512 } }
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "limits.memory (512) must be >= requests.memory (2048)")
}

// A resources block with requests but no limits is invalid: the CR encoder
// emits limits.{cpu,memory} as 0 (no omitempty) and the CRD requires them >= 1,
// so it would be rejected at apply. Validation must reject it up front and name
// the offending field.
func TestLoad_RequestsWithoutLimits_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	resources = { requests = { cpu = 1000, memory = 2048 } }
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "resources.limits.cpu and .memory must each be >= 1")
}

// Symmetrically, a resources block with limits but no requests is invalid:
// requests default to 0 and the CRD requires them >= 1.
func TestLoad_LimitsWithoutRequests_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	resources = { limits = { cpu = 1000, memory = 2048 } }
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "resources.requests.cpu and .memory must each be >= 1")
}

func TestLoad_ServiceImageKind_Parses(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "postgres"
	image = "postgres:16"
	env = { POSTGRES_USER = "meta", POSTGRES_PASSWORD = "meta", POSTGRES_DB = "meta" }
	ports = [5432]
	volume = "/var/lib/postgresql/data"
	healthcheck = ["CMD-SHELL", "pg_isready -U meta -d meta"]
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Services, 1)

	svc := cfg.Services[0]
	require.Equal(t, "postgres", svc.ID)
	require.Equal(t, "postgres:16", svc.Image)
	require.Empty(t, svc.Path)
	require.Equal(t, map[string]string{
		"POSTGRES_USER":     "meta",
		"POSTGRES_PASSWORD": "meta",
		"POSTGRES_DB":       "meta",
	}, svc.Env)
	require.Equal(t, []int{5432}, svc.Ports)
	require.Equal(t, "/var/lib/postgresql/data", svc.Volume)
	require.Equal(t, []string{"CMD-SHELL", "pg_isready -U meta -d meta"}, svc.Healthcheck)
}

func TestLoad_ServicePathKind_Parses(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "meta"
	path = "services/meta/cmd"
	env = { DB_DSN = "postgres://meta:meta@example-postgres-service:5432/meta?sslmode=disable" }
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Len(t, cfg.Services, 1)

	svc := cfg.Services[0]
	require.Equal(t, "meta", svc.ID)
	require.Empty(t, svc.Image)
	require.Equal(t, "services/meta/cmd", svc.Path)
	require.Empty(t, svc.Ports)
	require.Empty(t, svc.Volume)
	require.Empty(t, svc.Healthcheck)
}

func TestLoad_ServiceMissingID_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	image = "postgres:16"
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "services[0].id is required")
}

func TestLoad_ServiceImageAndPathBothSet_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "meta"
	image = "postgres:16"
	path = "services/meta/cmd"
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "must set exactly one of image or path")
}

func TestLoad_ServiceNeitherImageNorPath_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "meta"
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "must set exactly one of image or path")
}

func TestLoad_ServiceConfigDBAndDBBothSet_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "postgres"
	image = "postgres:16"
	config_db = true
	db = true
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot set both config_db and db")
}

func TestLoad_DuplicateServiceID_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "postgres"
	image = "postgres:16"

	[[services]]
	id = "postgres"
	image = "postgres:17"
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), `duplicate service id "postgres" at index 1`)
}

func TestLoad_ServiceTwoConfigDB_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "postgres"
	image = "postgres:16"
	config_db = true

	[[services]]
	id = "postgres2"
	image = "postgres:16"
	config_db = true
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "only one database per project")
}

func TestLoad_ServiceInvalidHealthcheck_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "meta"
	image = "meta:latest"
	healthcheck = ["RUN", "true"]
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be CMD, CMD-SHELL, or NONE")
}

func TestLoad_ServiceConfigDBMultiPort_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "postgres"
	image = "postgres:16"
	config_db = true
	ports = [8080, 5432]
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "config_db must declare at most one port")
}

func TestLoad_ServiceConfigDBNon5432Port_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "postgres"
	image = "postgres:16"
	config_db = true
	ports = [5433]
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "config_db port must be 5432")
}

func TestLoad_ServiceConfigDBWithPath_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "postgres"
	path = "services/postgres/"
	config_db = true
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "config_db must use image, not path")
}

func TestLoad_ServicePortOutOfRange_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "postgres"
	image = "postgres:16"
	ports = [70000]
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "port 70000 must be between 1 and 65535")
}

func TestLoad_ServiceRelativeVolume_ReturnsError(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"

	[[services]]
	id = "postgres"
	image = "postgres:16"
	volume = "var/lib/postgresql/data"
	`

	_, err := worldtoml.Load(strings.NewReader(sample))
	require.Error(t, err)
	require.Contains(t, err.Error(), "volume must be an absolute container path")
}

// limits == requests is a valid k8s config (guaranteed reservation == ceiling)
// and must be accepted — the exact boundary the `>=` comparison turns on, where
// an accidental `>` would wrongly reject it.
func TestLoad_LimitsEqualRequests_Allowed(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"

	[[shards]]
	id = "gameplay"
	resources = { requests = { cpu = 1000, memory = 1024 }, limits = { cpu = 1000, memory = 1024 } }
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.NotNil(t, cfg.Shards[0].Resources)
	require.Equal(t, int32(1000), cfg.Shards[0].Resources.Limits.CPU)
	require.Equal(t, int32(1024), cfg.Shards[0].Resources.Limits.Memory)
}

// TestGameService_IsBuiltFromSource covers the docker-backend kind switch:
// Path set => built from source, Image set => pulled. validate guarantees
// exactly one is set, so the two branches are mutually exclusive.
func TestGameService_IsBuiltFromSource(t *testing.T) {
	t.Parallel()

	require.True(t, worldtoml.GameService{Path: "services/meta/cmd"}.IsBuiltFromSource())
	require.False(t, worldtoml.GameService{Image: "postgres:16"}.IsBuiltFromSource())
}

// worldTomlFor builds a minimal valid world.toml with one field set to value.
func worldTomlFor(field, value string) string {
	org, project, shardID, serviceID := "argus", "example", "gameplay", "meta"

	switch field {
	case "organization":
		org = value
	case "project":
		project = value
	case "shardID":
		shardID = value
	case "serviceID":
		serviceID = value
	}

	return fmt.Sprintf(`
	organization = %q
	project = %q
	[[shards]]
	id = %q
	[[services]]
	id = %q
	image = "postgres:16"
	`, org, project, shardID, serviceID)
}

func TestLoad_CanonicalNames(t *testing.T) {
	t.Parallel()

	cases := []struct {
		field, value string
		ok           bool
	}{
		{"project", "Example", false},
		{"project", "my_proj", false},
		{"project", "-game", false},
		{"shardID", "Game", false},
		{"serviceID", "meta_svc", false},
		{"organization", "My_Org", true},
	}
	for _, c := range cases {
		t.Run(c.field+"="+c.value, func(t *testing.T) {
			t.Parallel()

			_, err := worldtoml.Load(strings.NewReader(worldTomlFor(c.field, c.value)))
			if c.ok {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, c.field+" contains invalid characters")
		})
	}
}
func TestLoad_AuthDefaultsToDev(t *testing.T) {
	t.Parallel()

	cfg, err := worldtoml.Load(strings.NewReader(`
organization = "argus"
project = "example"
[[shards]]
id = "game"
`))
	require.NoError(t, err)
	require.Equal(t, worldtoml.AuthModeDev, cfg.Auth.Mode)
	require.Empty(t, cfg.Auth.URL)
}

func TestLoad_AuthArgus(t *testing.T) {
	t.Parallel()

	cfg, err := worldtoml.Load(strings.NewReader(`
organization = "argus"
project = "example"
[auth]
mode = "argus"
url = "https://api.argus.dev/"
[[shards]]
id = "game"
`))
	require.NoError(t, err)
	require.Equal(t, worldtoml.AuthModeArgus, cfg.Auth.Mode)
	require.Equal(t, "https://api.argus.dev", cfg.Auth.URL) // trailing slash trimmed
}

func TestLoad_AuthRejectsBadSections(t *testing.T) {
	t.Parallel()

	tests := map[string]struct{ section, want string }{
		"unknown mode":      {"mode = \"none\"", `must be "argus" or "dev"`},
		"uppercase mode":    {"mode = \"ARGUS\"", `must be "argus" or "dev"`},
		"argus without url": {"mode = \"argus\"", "url is required"},
		"argus bad url":     {"mode = \"argus\"\nurl = \"api.argus.dev\"", "must be an http or https URL"},
		"missing host":      {"mode = \"argus\"\nurl = \"https://:8080\"", "must be an http or https URL"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := worldtoml.Load(strings.NewReader(`
organization = "argus"
project = "example"
[auth]
` + tt.section + `
[[shards]]
id = "game"
`))
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestLoad_AuthDevIgnoresURL(t *testing.T) {
	t.Parallel()

	cfg, err := worldtoml.Load(strings.NewReader(`
organization = "argus"
project = "example"
[auth]
mode = "dev"
url = "https://api.argus.dev"
[[shards]]
id = "game"
`))
	require.NoError(t, err)
	require.Equal(t, worldtoml.AuthModeDev, cfg.Auth.Mode)
}

func TestLoad_ShardModeNormalizedAndChecked(t *testing.T) {
	t.Parallel()

	cfg, err := worldtoml.Load(strings.NewReader(`
organization = "argus"
project = "example"
[[shards]]
id = "game"
mode = " follower "
`))
	require.NoError(t, err)
	require.Equal(t, worldtoml.ShardModeFollower, cfg.Shards[0].Mode)

	_, err = worldtoml.Load(strings.NewReader(`
organization = "argus"
project = "example"
[[shards]]
id = "game"
mode = "PRIMARY"
`))
	require.ErrorContains(t, err, "must be LEADER or FOLLOWER")
}

// World appends /auth/jwks to the URL string, so anything after the path is rejected
// and every trailing slash is dropped.
func TestLoad_AuthURLShape(t *testing.T) {
	const worldToml = "organization = \"o\"\nproject = \"g\"\n[[shards]]\nid = \"a\"\npath = \"a\"\n[auth]\nmode = \"argus\"\n"
	for _, bad := range []string{
		"https://api.argus.dev?x=1", "https://api.argus.dev/#frag", "https://api.argus.dev/?", "https://api.argus.dev/#",
	} {
		_, err := worldtoml.Load(strings.NewReader(worldToml + "url = \"" + bad + "\"\n"))
		if err == nil || !strings.Contains(err.Error(), "query or fragment") {
			t.Errorf("%s: err = %v, want a query/fragment rejection", bad, err)
		}
	}

	cfg, err := worldtoml.Load(strings.NewReader(worldToml + "url = \"https://api.argus.dev//\"\n"))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Auth.URL != "https://api.argus.dev" {
		t.Errorf("url = %q, want every trailing slash dropped", cfg.Auth.URL)
	}
}

// TestLoad_CanonicalNameTooLong rejects project, shard, and service IDs that exceed
// the 63-character DNS-1123 label limit. Each gets a dedicated "too long" error
// rather than the misleading "invalid characters" message, because the character
// set is otherwise canonical.
func TestLoad_CanonicalNameTooLong(t *testing.T) {
	t.Parallel()

	overLen := strings.Repeat("a", 64)

	cases := []struct {
		field, value, wantErr string
	}{
		{"project", overLen, "project is too long (max 63 characters)"},
		{"shardID", overLen, "shardID is too long (max 63 characters)"},
		{"serviceID", overLen, "serviceID is too long (max 63 characters)"},
	}
	for _, c := range cases {
		t.Run(c.field, func(t *testing.T) {
			t.Parallel()

			_, err := worldtoml.Load(strings.NewReader(worldTomlFor(c.field, c.value)))
			require.Error(t, err)
			require.Contains(t, err.Error(), c.wantErr)
			// Must NOT say "invalid characters" — the charset is fine, only length is wrong.
			require.NotContains(t, err.Error(), "contains invalid characters")
		})
	}
}

// TestLoad_CanonicalNameMaxLengthAccepted locks the boundary: a 63-character
// canonical name (project, shard, service) is accepted — the limit is <= 63,
// not < 63.
func TestLoad_CanonicalNameMaxLengthAccepted(t *testing.T) {
	t.Parallel()

	maxLen := strings.Repeat("a", 63)

	for _, field := range []string{"project", "shardID", "serviceID"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()

			cfg, err := worldtoml.Load(strings.NewReader(worldTomlFor(field, maxLen)))
			require.NoError(t, err)

			switch field {
			case "project":
				require.Equal(t, maxLen, cfg.Project)
			case "shardID":
				require.Equal(t, maxLen, cfg.Shards[0].ID)
			case "serviceID":
				require.Equal(t, maxLen, cfg.Services[0].ID)
			}
		})
	}
}

// TestLoad_PoolExpansionExceedsLabelLength rejects a shard whose pool-expanded
// instance IDs ("base-2", "base-3", …) exceed the 63-character DNS-1123 label
// limit. The base shard ID passes normal validation, so this is the only layer
// that catches the expansion overflow.
func TestLoad_PoolExpansionExceedsLabelLength(t *testing.T) {
	t.Parallel()

	// 62-char base + "-2" (2 chars) = 64 — over the limit.
	overBase := strings.Repeat("a", 62)

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "%s"
	pool_size = 2
	`

	_, err := worldtoml.Load(strings.NewReader(fmt.Sprintf(sample, overBase)))
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds the 63-character DNS-1123 label limit")
	require.Contains(t, err.Error(), overBase+"-2")
}

// TestLoad_PoolExpansionAtLabelLengthAccepted locks the boundary: a 61-char base
// + "-2" = 63 chars, which is exactly at the limit and must be accepted.
func TestLoad_PoolExpansionAtLabelLengthAccepted(t *testing.T) {
	t.Parallel()

	// 61-char base + "-2" (2 chars) = 63 — exactly at the limit.
	base := strings.Repeat("a", 61)

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "%s"
	pool_size = 2
	`

	cfg, err := worldtoml.Load(strings.NewReader(fmt.Sprintf(sample, base)))
	require.NoError(t, err)
	require.Len(t, cfg.Shards, 2)
	require.Equal(t, base+"-2", cfg.Shards[1].InstanceID)
	require.Len(t, cfg.Shards[1].InstanceID, 63)
}

func TestLoad_ShardLogLevelNormalized(t *testing.T) {
	t.Parallel()

	const sample = `
	organization = "argus"
	project = "example"
	[[shards]]
	id = "game"
	log_level = "  DEBUG  "
	`

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.Equal(t, "debug", cfg.Shards[0].LogLevel)
}

func TestLoad_RejectsEscapingOrAbsoluteShardPath(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"../escape", "/etc/passwd", "shards/../../outside"} {
		t.Run(bad, func(t *testing.T) {
			t.Parallel()

			sample := fmt.Sprintf(`
			organization = "argus"
			project = "example"
			[[shards]]
			id = "game"
			path = %q
			`, bad)

			_, err := worldtoml.Load(strings.NewReader(sample))
			require.Error(t, err)
			require.Contains(t, err.Error(), "relative path inside the project")
		})
	}
}
