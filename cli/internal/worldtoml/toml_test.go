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

type loadErrorCase struct {
	name           string
	input          string
	wantErrs       []string
	wantNotContain []string
}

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

func worldTOML(body string) string {
	return "organization = \"argus\"\nproject = \"example\"\n" + body
}

func shardTOML(id, extra string) string {
	return worldTOML("[[shards]]\nid = \"" + id + "\"\n" + extra)
}

func serviceTOML(services string) string {
	return shardTOML("gameplay", services)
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

func runLoadErrorCases(t *testing.T, cases []loadErrorCase) {
	t.Helper()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := worldtoml.Load(strings.NewReader(tc.input))
			require.Error(t, err)

			for _, want := range tc.wantErrs {
				require.Contains(t, err.Error(), want)
			}

			for _, forbidden := range tc.wantNotContain {
				require.NotContains(t, err.Error(), forbidden)
			}
		})
	}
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
	var (
		cfg worldtoml.Config
		err error
	)

	stderr := captureStderr(t, func() {
		cfg, err = worldtoml.Load(strings.NewReader(worldTOML("unknown = 123\n[[shards]]\nid = \"s1\"\n")))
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

	cleanStderr := captureStderr(t, func() {
		cfg, err = worldtoml.Load(strings.NewReader(shardTOML("s1", "")))
	})
	require.NoError(t, err)
	assert.Empty(t, cleanStderr)
	assert.Empty(t, cfg.UnknownKeys)

	warnBuf.Reset()
	worldtoml.WarnUnknownKeys(&warnBuf, cfg.UnknownKeys)
	assert.Empty(t, warnBuf.String())
}

func TestLoadFile_ParsesSampleConfig(t *testing.T) {
	t.Parallel()

	sample := worldTOML(`
[[shards]]
id = "matchmaking"
[[shards]]
id = "chat"
log_level = "warn"
[[shards]]
id = "game"
path = "shards/example/"
`)

	path := t.TempDir() + "/config.toml"
	require.NoError(t, os.WriteFile(path, []byte(sample), 0o600))

	cfg, err := worldtoml.LoadFile(path)
	require.NoError(t, err)
	require.Equal(t, "argus", cfg.Organization)
	require.Equal(t, "example", cfg.Project)
	require.Len(t, cfg.Shards, 3)
}

func TestLoad_IdentityValidationErrors(t *testing.T) {
	t.Parallel()

	runLoadErrorCases(t, []loadErrorCase{
		{
			// Organization is checked first, so we get that error when both are missing.
			name:     "missing_organization",
			input:    "[[shards]]\nid = \"s1\"\n",
			wantErrs: []string{"world.toml is missing an Organization"},
		},
		{
			name:           "missing_only_project",
			input:          "organization = \"argus\"\n[[shards]]\nid = \"s1\"\n",
			wantErrs:       []string{"world.toml is missing an Project"},
			wantNotContain: []string{"organization, project"},
		},
		{
			name:     "no_shards",
			input:    worldTOML(""),
			wantErrs: []string{"at least one shard is required"},
		},
		{
			name:     "shard_missing_id",
			input:    worldTOML("[[shards]]\nlog_level = \"info\"\n"),
			wantErrs: []string{"shards[0].id is required"},
		},
		{
			name:     "duplicate_shard_id",
			input:    shardTOML("s1", "[[shards]]\nid = \"s1\"\n"),
			wantErrs: []string{`duplicate shard id "s1" at index 1`},
		},
		{
			name:     "project_special_characters",
			input:    "organization = \"argus\"\nproject = \"example@#$\"\n[[shards]]\nid = \"s1\"\n",
			wantErrs: []string{"project contains invalid characters"},
		},
		{
			name:     "empty_organization_after_normalization",
			input:    "organization = \"   \"\nproject = \"example\"\n[[shards]]\nid = \"s1\"\n",
			wantErrs: []string{"organization cannot be empty after removing spaces"},
		},
		{
			name:     "empty_project_after_normalization",
			input:    "organization = \"argus\"\nproject = \"!@#$%^&*()\"\n[[shards]]\nid = \"s1\"\n",
			wantErrs: []string{"project contains invalid characters"},
		},
		{
			name:     "empty_shard_id_after_normalization",
			input:    shardTOML("   ", ""),
			wantErrs: []string{"shardID cannot be empty after removing spaces"},
		},
		{
			name:     "shard_id_special_characters",
			input:    shardTOML("shard@#$", ""),
			wantErrs: []string{"shardID contains invalid characters"},
		},
	})
}

func TestLoad_SpaceNormalization(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		org         string
		project     string
		shardID     string
		wantOrg     string
		wantProject string
		wantShardID string
	}{
		{
			name:        "organization_with_spaces",
			org:         "argus labs",
			project:     "example",
			shardID:     "s1",
			wantOrg:     "arguslabs",
			wantProject: "example",
			wantShardID: "s1",
		},
		{
			name:        "shard_id_with_spaces",
			org:         "argus",
			project:     "example",
			shardID:     "shard 1",
			wantOrg:     "argus",
			wantProject: "example",
			wantShardID: "shard1",
		},
		{
			name:        "all_fields_with_spaces",
			org:         "argus labs",
			project:     "example game",
			shardID:     "shard 1",
			wantOrg:     "arguslabs",
			wantProject: "examplegame",
			wantShardID: "shard1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			input := fmt.Sprintf(
				"organization = %q\nproject = %q\n[[shards]]\nid = %q\n",
				tc.org, tc.project, tc.shardID,
			)
			cfg, err := worldtoml.Load(strings.NewReader(input))
			require.NoError(t, err)
			require.Equal(t, tc.wantOrg, cfg.Organization)
			require.Equal(t, tc.wantProject, cfg.Project)
			require.Equal(t, tc.wantShardID, cfg.Shards[0].ID)
		})
	}
}

func TestLoad_PoolSizeDefaultsToOne(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		extra string
	}{
		{name: "omitted", extra: ""},
		{name: "explicit_zero", extra: "pool_size = 0\n"},
		{name: "negative", extra: "pool_size = -1\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := worldtoml.Load(strings.NewReader(shardTOML("game", tc.extra)))
			require.NoError(t, err)
			require.Len(t, cfg.Shards, 1)
			require.Equal(t, "game", cfg.Shards[0].ID)
			require.Equal(t, 1, cfg.Shards[0].PoolSize)
		})
	}
}

func TestLoad_PoolSizeExpansion(t *testing.T) {
	t.Parallel()

	// 61-char base + "-2" (2 chars) = 63 — exactly at the DNS-1123 label limit.
	maxLabelBase := strings.Repeat("a", 61)

	cases := []struct {
		name  string
		input string
		check func(t *testing.T, cfg worldtoml.Config)
	}{
		{
			name:  "numbered_replicas",
			input: shardTOML("game", "pool_size = 3\n[[shards]]\nid = \"chat\"\n"),
			check: func(t *testing.T, cfg worldtoml.Config) {
				t.Helper()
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
			},
		},
		{
			name:  "inherits_log_level_and_otel",
			input: shardTOML("game", "pool_size = 2\nlog_level = \"warn\"\nenable_otel = true\n"),
			check: func(t *testing.T, cfg worldtoml.Config) {
				t.Helper()
				require.Len(t, cfg.Shards, 2)

				for _, s := range cfg.Shards {
					require.Equal(t, "warn", s.LogLevel)
					require.True(t, s.EnableOTEL)
				}
			},
		},
		{
			name: "inherits_k8s_fields",
			input: shardTOML("gameplay", "pool_size = 3\ntick_rate = 20\nmode = \"LEADER\"\n"+
				"resources = { requests = { cpu = 250, memory = 256 }, limits = { cpu = 1000, memory = 1024 } }\n"),
			check: func(t *testing.T, cfg worldtoml.Config) {
				t.Helper()
				require.Len(t, cfg.Shards, 3)

				for i, s := range cfg.Shards {
					require.Equal(t, int32(20), s.TickRate, "shard %d", i)
					require.Equal(t, "LEADER", s.Mode, "shard %d", i)
					require.NotNil(t, s.Resources, "shard %d", i)
					require.Equal(t, int32(250), s.Resources.Requests.CPU, "shard %d", i)
					require.Equal(t, int32(1024), s.Resources.Limits.Memory, "shard %d", i)
				}
			},
		},
		{
			// Boundary test for the upper bound: pool_size == 100 must expand normally
			// (an accidental >= in the comparison would wrongly reject it).
			name:  "at_max_100",
			input: shardTOML("game", "pool_size = 100\n"),
			check: func(t *testing.T, cfg worldtoml.Config) {
				t.Helper()
				require.Len(t, cfg.Shards, 100)
				require.Equal(t, "game", cfg.Shards[0].InstanceID)
				require.Equal(t, "game-2", cfg.Shards[1].InstanceID)
				require.Equal(t, "game-100", cfg.Shards[99].InstanceID)

				for i := range cfg.Shards {
					require.Equal(t, 1, cfg.Shards[i].PoolSize, "shard %d", i)
				}
			},
		},
		{
			// Locks the boundary: 61-char base + "-2" = 63 chars, exactly at the limit.
			name:  "at_label_length_63",
			input: shardTOML(maxLabelBase, "pool_size = 2\n"),
			check: func(t *testing.T, cfg worldtoml.Config) {
				t.Helper()
				require.Len(t, cfg.Shards, 2)
				require.Equal(t, maxLabelBase+"-2", cfg.Shards[1].InstanceID)
				require.Len(t, cfg.Shards[1].InstanceID, 63)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := worldtoml.Load(strings.NewReader(tc.input))
			require.NoError(t, err)
			tc.check(t, cfg)
		})
	}
}

func TestLoad_PoolSizeValidationErrors(t *testing.T) {
	t.Parallel()

	// 11 shards at the per-shard max (100) -> total 1100 > 1024, exercising expandPools' total guard.
	var totalOverflow strings.Builder
	totalOverflow.WriteString(worldTOML(""))

	for i := range 11 {
		fmt.Fprintf(&totalOverflow, "[[shards]]\nid = \"s%d\"\npool_size = 100\n", i)
	}

	// 62-char base + "-2" (2 chars) = 64 — over the 63-char DNS-1123 label limit.
	overBase := strings.Repeat("a", 62)

	runLoadErrorCases(t, []loadErrorCase{
		{
			// Error should name both the colliding ID and the two source shards.
			name:     "collides_with_explicit_id",
			input:    shardTOML("game", "pool_size = 2\n[[shards]]\nid = \"game-2\"\n"),
			wantErrs: []string{`"game-2"`, `"game"`, "pool_size"},
		},
		{
			// Reproduces the reported OOM from a mistyped pool_size before expandPools allocates.
			name:     "huge_pool_size",
			input:    shardTOML("game", "pool_size = 100000000000\n"),
			wantErrs: []string{"shards[0]", "game", "pool_size", "100000000000", "exceeds maximum"},
		},
		{
			// Exercises one above the per-shard cap (100).
			name:     "above_max_101",
			input:    shardTOML("game", "pool_size = 101\n"),
			wantErrs: []string{"shards[0] (game) pool_size 101 exceeds maximum of 100"},
		},
		{
			// Must be the total error, not a per-shard error.
			name:  "total_instances_above_max",
			input: totalOverflow.String(),
			wantErrs: []string{
				"total expanded shard instances 1100 exceeds maximum of 1024",
				"reduce pool_size across shards",
			},
			wantNotContain: []string{"pool_size 100 exceeds maximum"},
		},
		{
			// Base shard ID passes normal validation; pool expansion catches the "-2" overflow.
			name:     "exceeds_label_length",
			input:    shardTOML(overBase, "pool_size = 2\n"),
			wantErrs: []string{"exceeds the 63-character DNS-1123 label limit", overBase + "-2"},
		},
	})
}

func TestLoad_ParsesTickRateModeAndResources(t *testing.T) {
	t.Parallel()

	sample := shardTOML("gameplay",
		"tick_rate = 20\nmode = \"LEADER\"\n"+
			"resources = { requests = { cpu = 250, memory = 256 }, limits = { cpu = 1000, memory = 1024 } }\n"+
			"[[shards]]\nid = \"meta\"\n")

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

// TestLoad_TickRate checks negative tick rates and the nanosecond-interval upper bound
// enforced at shard boot (review F14).
func TestLoad_TickRate(t *testing.T) {
	t.Parallel()

	t.Run("negative", func(t *testing.T) {
		t.Parallel()

		_, err := worldtoml.Load(strings.NewReader(shardTOML("gameplay", "tick_rate = -1\n")))
		require.ErrorContains(t, err, "tick_rate must be non-negative")
	})

	t.Run("at_max_allowed", func(t *testing.T) {
		t.Parallel()

		input := shardTOML("gameplay", fmt.Sprintf("tick_rate = %d\n", world.MaxTickRate))
		cfg, err := worldtoml.Load(strings.NewReader(input))
		require.NoError(t, err)
		require.Equal(t, int32(world.MaxTickRate), cfg.Shards[0].TickRate)
	})

	t.Run("above_max_no_interval", func(t *testing.T) {
		t.Parallel()

		input := shardTOML("gameplay", fmt.Sprintf("tick_rate = %d\n", world.MaxTickRate+1))
		_, err := worldtoml.Load(strings.NewReader(input))
		require.ErrorIs(t, err, world.ErrInvalidTickRate)
		require.ErrorContains(t, err, "shards[0].tick_rate")
	})
}

func TestLoad_ResourceValidationErrors(t *testing.T) {
	t.Parallel()

	resTOML := func(expr string) string {
		return shardTOML("gameplay", "resources = "+expr+"\n")
	}

	runLoadErrorCases(t, []loadErrorCase{
		{
			name:     "negative_request",
			input:    resTOML("{ requests = { cpu = -1, memory = 256 }, limits = { cpu = 1000, memory = 1024 } }"),
			wantErrs: []string{"resources.requests.cpu and .memory must each be >= 1"},
		},
		{
			name:     "negative_limit",
			input:    resTOML("{ requests = { cpu = 250, memory = 256 }, limits = { cpu = 1000, memory = -1 } }"),
			wantErrs: []string{"resources.limits.cpu and .memory must each be >= 1"},
		},
		{
			name:     "cpu_limit_below_request",
			input:    resTOML("{ requests = { cpu = 1000, memory = 256 }, limits = { cpu = 250, memory = 1024 } }"),
			wantErrs: []string{"limits.cpu (250) must be >= requests.cpu (1000)"},
		},
		{
			name:     "memory_limit_below_request",
			input:    resTOML("{ requests = { cpu = 250, memory = 2048 }, limits = { cpu = 1000, memory = 512 } }"),
			wantErrs: []string{"limits.memory (512) must be >= requests.memory (2048)"},
		},
		{
			// CR encoder emits limits.{cpu,memory} as 0 and CRD requires them >= 1.
			name:     "requests_without_limits",
			input:    resTOML("{ requests = { cpu = 1000, memory = 2048 } }"),
			wantErrs: []string{"resources.limits.cpu and .memory must each be >= 1"},
		},
		{
			// Symmetrically, limits without requests defaults requests to 0, which CRD rejects.
			name:     "limits_without_requests",
			input:    resTOML("{ limits = { cpu = 1000, memory = 2048 } }"),
			wantErrs: []string{"resources.requests.cpu and .memory must each be >= 1"},
		},
	})
}

// TestLoad_LimitsEqualRequests_Allowed checks that limits == requests is accepted
// (guaranteed reservation == ceiling), locking the >= boundary against an accidental >.
func TestLoad_LimitsEqualRequests_Allowed(t *testing.T) {
	t.Parallel()

	sample := shardTOML("gameplay",
		"resources = { requests = { cpu = 1000, memory = 1024 }, limits = { cpu = 1000, memory = 1024 } }\n")

	cfg, err := worldtoml.Load(strings.NewReader(sample))
	require.NoError(t, err)
	require.NotNil(t, cfg.Shards[0].Resources)
	require.Equal(t, int32(1000), cfg.Shards[0].Resources.Limits.CPU)
	require.Equal(t, int32(1024), cfg.Shards[0].Resources.Limits.Memory)
}

func TestLoad_ServiceKinds_Parses(t *testing.T) {
	t.Parallel()

	t.Run("image_kind", func(t *testing.T) {
		t.Parallel()

		sample := serviceTOML(`
[[services]]
id = "postgres"
image = "postgres:16"
env = { POSTGRES_USER = "meta", POSTGRES_PASSWORD = "meta", POSTGRES_DB = "meta" }
ports = [5432]
volume = "/var/lib/postgresql/data"
healthcheck = ["CMD-SHELL", "pg_isready -U meta -d meta"]
`)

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
	})

	t.Run("path_kind", func(t *testing.T) {
		t.Parallel()

		sample := serviceTOML(`
[[services]]
id = "meta"
path = "services/meta/cmd"
env = { DB_DSN = "postgres://meta:meta@example-postgres-service:5432/meta?sslmode=disable" }
`)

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
	})
}

func TestLoad_ServiceValidationErrors(t *testing.T) {
	t.Parallel()

	postgresTOML := func(extra string) string {
		return serviceTOML("[[services]]\nid = \"postgres\"\nimage = \"postgres:16\"\n" + extra)
	}

	runLoadErrorCases(t, []loadErrorCase{
		{
			name:     "missing_id",
			input:    serviceTOML("[[services]]\nimage = \"postgres:16\"\n"),
			wantErrs: []string{"services[0].id is required"},
		},
		{
			name: "image_and_path_both_set",
			input: serviceTOML(
				"[[services]]\nid = \"meta\"\nimage = \"postgres:16\"\npath = \"services/meta/cmd\"\n",
			),
			wantErrs: []string{"must set exactly one of image or path"},
		},
		{
			name:     "neither_image_nor_path",
			input:    serviceTOML("[[services]]\nid = \"meta\"\n"),
			wantErrs: []string{"must set exactly one of image or path"},
		},
		{
			name:     "config_db_and_db_both_set",
			input:    postgresTOML("config_db = true\ndb = true\n"),
			wantErrs: []string{"cannot set both config_db and db"},
		},
		{
			name:     "duplicate_service_id",
			input:    postgresTOML("[[services]]\nid = \"postgres\"\nimage = \"postgres:17\"\n"),
			wantErrs: []string{`duplicate service id "postgres" at index 1`},
		},
		{
			name: "two_config_db",
			input: postgresTOML(
				"config_db = true\n[[services]]\nid = \"postgres2\"\nimage = \"postgres:16\"\nconfig_db = true\n",
			),
			wantErrs: []string{"only one database per project"},
		},
		{
			name: "invalid_healthcheck",
			input: serviceTOML(
				"[[services]]\nid = \"meta\"\nimage = \"meta:latest\"\nhealthcheck = [\"RUN\", \"true\"]\n",
			),
			wantErrs: []string{"must be CMD, CMD-SHELL, or NONE"},
		},
		{
			name:     "config_db_multi_port",
			input:    postgresTOML("config_db = true\nports = [8080, 5432]\n"),
			wantErrs: []string{"config_db must declare at most one port"},
		},
		{
			name:     "config_db_non_5432_port",
			input:    postgresTOML("config_db = true\nports = [5433]\n"),
			wantErrs: []string{"config_db port must be 5432"},
		},
		{
			name: "config_db_with_path",
			input: serviceTOML(
				"[[services]]\nid = \"postgres\"\npath = \"services/postgres/\"\nconfig_db = true\n",
			),
			wantErrs: []string{"config_db must use image, not path"},
		},
		{
			name:     "port_out_of_range",
			input:    postgresTOML("ports = [70000]\n"),
			wantErrs: []string{"port 70000 must be between 1 and 65535"},
		},
		{
			name:     "relative_volume",
			input:    postgresTOML("volume = \"var/lib/postgresql/data\"\n"),
			wantErrs: []string{"volume must be an absolute container path"},
		},
	})
}

// TestGameService_IsBuiltFromSource covers the docker-backend kind switch:
// Path set => built from source, Image set => pulled. validate guarantees
// exactly one is set, so the two branches are mutually exclusive.
func TestGameService_IsBuiltFromSource(t *testing.T) {
	t.Parallel()

	require.True(t, worldtoml.GameService{Path: "services/meta/cmd"}.IsBuiltFromSource())
	require.False(t, worldtoml.GameService{Image: "postgres:16"}.IsBuiltFromSource())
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

// TestLoad_CanonicalNameLength checks the 63-character DNS-1123 label boundary
// for project, shard, and service IDs: 63 chars is accepted, 64 chars fails
// with the dedicated "too long" error rather than "invalid characters".
func TestLoad_CanonicalNameLength(t *testing.T) {
	t.Parallel()

	maxLen := strings.Repeat("a", 63)
	overLen := strings.Repeat("a", 64)

	for _, field := range []string{"project", "shardID", "serviceID"} {
		t.Run("too_long_"+field, func(t *testing.T) {
			t.Parallel()

			_, err := worldtoml.Load(strings.NewReader(worldTomlFor(field, overLen)))
			require.Error(t, err)
			require.Contains(t, err.Error(), field+" is too long (max 63 characters)")
			// Must NOT say "invalid characters" — the charset is fine, only length is wrong.
			require.NotContains(t, err.Error(), "contains invalid characters")
		})

		t.Run("max_length_"+field, func(t *testing.T) {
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

func TestLoad_AuthValid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		input    string
		wantMode string
		wantURL  string
		checkURL bool
	}{
		{
			name:     "defaults_to_dev",
			input:    shardTOML("game", ""),
			wantMode: worldtoml.AuthModeDev,
			wantURL:  "",
			checkURL: true,
		},
		{
			// Trailing slash trimmed.
			name: "argus_trims_trailing_slash",
			input: worldTOML(
				"[auth]\nmode = \"argus\"\nurl = \"https://api.argus.dev/\"\n[[shards]]\nid = \"game\"\n",
			),
			wantMode: worldtoml.AuthModeArgus,
			wantURL:  "https://api.argus.dev",
			checkURL: true,
		},
		{
			// World appends /auth/jwks to the URL string, so every trailing slash is dropped.
			name: "argus_trims_multiple_trailing_slashes",
			input: "organization = \"o\"\nproject = \"g\"\n[[shards]]\nid = \"a\"\npath = \"a\"\n" +
				"[auth]\nmode = \"argus\"\nurl = \"https://api.argus.dev//\"\n",
			wantMode: worldtoml.AuthModeArgus,
			wantURL:  "https://api.argus.dev",
			checkURL: true,
		},
		{
			name: "dev_ignores_url",
			input: worldTOML(
				"[auth]\nmode = \"dev\"\nurl = \"https://api.argus.dev\"\n[[shards]]\nid = \"game\"\n",
			),
			wantMode: worldtoml.AuthModeDev,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := worldtoml.Load(strings.NewReader(tc.input))
			require.NoError(t, err)
			require.Equal(t, tc.wantMode, cfg.Auth.Mode)

			if tc.checkURL {
				require.Equal(t, tc.wantURL, cfg.Auth.URL)
			}
		})
	}
}

func TestLoad_AuthRejectsBadSections(t *testing.T) {
	t.Parallel()

	authTOML := func(section string) string {
		return worldTOML("[auth]\n" + section + "\n[[shards]]\nid = \"game\"\n")
	}

	// World appends /auth/jwks to the URL string, so query strings and fragments are rejected.
	urlShapeTOML := func(url string) string {
		return "organization = \"o\"\nproject = \"g\"\n[[shards]]\nid = \"a\"\npath = \"a\"\n" +
			"[auth]\nmode = \"argus\"\nurl = \"" + url + "\"\n"
	}

	runLoadErrorCases(t, []loadErrorCase{
		{name: "unknown_mode", input: authTOML(`mode = "none"`), wantErrs: []string{`must be "argus" or "dev"`}},
		{name: "uppercase_mode", input: authTOML(`mode = "ARGUS"`), wantErrs: []string{`must be "argus" or "dev"`}},
		{name: "argus_without_url", input: authTOML(`mode = "argus"`), wantErrs: []string{"url is required"}},
		{
			name:     "argus_bad_url",
			input:    authTOML("mode = \"argus\"\nurl = \"api.argus.dev\""),
			wantErrs: []string{"must be an http or https URL"},
		},
		{
			name:     "missing_host",
			input:    authTOML("mode = \"argus\"\nurl = \"https://:8080\""),
			wantErrs: []string{"must be an http or https URL"},
		},
		{
			name:     "url_with_query",
			input:    urlShapeTOML("https://api.argus.dev?x=1"),
			wantErrs: []string{"query or fragment"},
		},
		{
			name:     "url_with_fragment",
			input:    urlShapeTOML("https://api.argus.dev/#frag"),
			wantErrs: []string{"query or fragment"},
		},
		{
			name:     "url_with_empty_query",
			input:    urlShapeTOML("https://api.argus.dev/?"),
			wantErrs: []string{"query or fragment"},
		},
		{
			name:     "url_with_empty_fragment",
			input:    urlShapeTOML("https://api.argus.dev/#"),
			wantErrs: []string{"query or fragment"},
		},
	})
}

func TestLoad_ShardModeNormalizedAndChecked(t *testing.T) {
	t.Parallel()

	cfg, err := worldtoml.Load(strings.NewReader(shardTOML("game", "mode = \" follower \"\n")))
	require.NoError(t, err)
	require.Equal(t, worldtoml.ShardModeFollower, cfg.Shards[0].Mode)

	_, err = worldtoml.Load(strings.NewReader(shardTOML("game", "mode = \"PRIMARY\"\n")))
	require.ErrorContains(t, err, "must be LEADER or FOLLOWER")
}

func TestLoad_ShardLogLevelNormalized(t *testing.T) {
	t.Parallel()

	cfg, err := worldtoml.Load(strings.NewReader(shardTOML("game", "log_level = \"  DEBUG  \"\n")))
	require.NoError(t, err)
	require.Equal(t, "debug", cfg.Shards[0].LogLevel)
}

func TestLoad_RejectsEscapingOrAbsoluteShardPath(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"../escape", "/etc/passwd", "shards/../../outside"} {
		t.Run(bad, func(t *testing.T) {
			t.Parallel()

			_, err := worldtoml.Load(strings.NewReader(shardTOML("game", fmt.Sprintf("path = %q\n", bad))))
			require.Error(t, err)
			require.Contains(t, err.Error(), "relative path inside the project")
		})
	}
}
