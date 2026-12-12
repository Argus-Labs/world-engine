//nolint:testpackage // Exercises unexported helpers and state transitions.
package service

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/network"

	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

func TestConfigDBDSN(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  worldtoml.Config
		want string
	}{
		{
			name: "no config_db service",
			cfg: worldtoml.Config{
				Project:  "rampage",
				Services: []worldtoml.GameService{{ID: "postgres", Image: "postgres:16"}},
			},
			want: "",
		},
		{
			name: "ignores service env, uses default creds + project-named db",
			cfg: worldtoml.Config{
				Project: "rampage",
				Services: []worldtoml.GameService{
					{
						ID:       "postgres",
						ConfigDB: true,
						Env: map[string]string{
							"POSTGRES_USER":     "meta",
							"POSTGRES_PASSWORD": "meta",
							"POSTGRES_DB":       "meta",
						},
						Ports: []int{5432},
					},
				},
			},
			want: "postgres://postgres:postgres@rampage-postgres-service:5432/rampage?sslmode=disable",
		},
		{
			name: "defaults to 5432 and project db when ports absent",
			cfg: worldtoml.Config{
				Project:  "game",
				Services: []worldtoml.GameService{{ID: "db", ConfigDB: true}},
			},
			want: "postgres://postgres:postgres@game-db-service:5432/game?sslmode=disable",
		},
		{
			// One config_db per project (enforced by validateServices); the DSN always
			// uses the in-network Postgres port (5432), not the declared host port. A
			// declared port is pinned to 5432 by validateServices anyway.
			name: "uses the in-network Postgres port, not the declared port",
			cfg: worldtoml.Config{
				Project: "game",
				Services: []worldtoml.GameService{
					{ID: "primary", ConfigDB: true, Ports: []int{5432}},
				},
			},
			want: "postgres://postgres:postgres@game-primary-service:5432/game?sslmode=disable",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := configDBDSN(tt.cfg); got != tt.want {
				t.Fatalf("configDBDSN() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestShardDBDSN(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  worldtoml.Config
		want string
	}{
		{
			name: "auto-provisioned project db by default",
			cfg: worldtoml.Config{
				Project:  "rampage",
				Services: []worldtoml.GameService{{ID: "meta", Path: "services/meta/cmd", DB: true}},
			},
			want: "postgres://postgres:postgres@rampage-db:5432/rampage?sslmode=disable",
		},
		{
			name: "explicit config_db service takes precedence over auto",
			cfg: worldtoml.Config{
				Project: "rampage",
				Services: []worldtoml.GameService{
					{ID: "postgres", Image: "postgres:16", ConfigDB: true, Ports: []int{5432}},
					{ID: "meta", Path: "services/meta/cmd", DB: true},
				},
			},
			want: "postgres://postgres:postgres@rampage-postgres-service:5432/rampage?sslmode=disable",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := ShardDBDSN(tt.cfg); got != tt.want {
				t.Fatalf("ShardDBDSN() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNeedsAutoProjectDB(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  worldtoml.Config
		want bool
	}{
		{
			name: "no config_db -> auto-provision",
			cfg: worldtoml.Config{
				Project:  "rampage",
				Services: []worldtoml.GameService{{ID: "meta", Path: "x", DB: true}},
			},
			want: true,
		},
		{
			name: "explicit config_db replaces it",
			cfg: worldtoml.Config{Project: "rampage", Services: []worldtoml.GameService{
				{ID: "postgres", Image: "postgres:16", ConfigDB: true},
				{ID: "meta", Path: "x", DB: true},
			}},
			want: false,
		},
		{
			name: "shards alone still get a project db",
			cfg:  worldtoml.Config{Project: "rampage", Services: []worldtoml.GameService{{ID: "meta", Path: "x"}}},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := NeedsAutoProjectDB(tt.cfg); got != tt.want {
				t.Fatalf("NeedsAutoProjectDB() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestBuildCardinalEnvSharesProjectDB locks that shards read the SAME DSN the
// db = true service does (one database per project) — the coupling that lets the
// meta service seed config the shards then load.
func TestBuildCardinalEnvSharesProjectDB(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		WorldToml: worldtoml.Config{
			Project:  "rampage",
			Services: []worldtoml.GameService{{ID: "meta", Path: "services/meta/cmd", DB: true}},
		},
	}

	env := buildCardinalEnv(cfg, worldtoml.Shard{ID: "gameplay", InstanceID: "gameplay"})
	if !slices.Contains(env, "DB_DSN=postgres://postgres:postgres@rampage-db:5432/rampage?sslmode=disable") {
		t.Fatalf("expected shard DB_DSN to point at the auto project db, got %#v", env)
	}
}

func TestCardinalFromShardUsesLogicalIDForImageAndInstanceIDForContainer(t *testing.T) {
	t.Parallel()

	cfg := &Config{WorldToml: worldtoml.Config{Project: "world"}}
	svc := CardinalFromShard(cfg, worldtoml.Shard{
		ID:         "game",
		InstanceID: "game-2",
		Path:       "shards/game/",
	}, 0)

	if svc.Name != "world-game-2-shard" {
		t.Fatalf("expected container name %q, got %q", "world-game-2-shard", svc.Name)
	}

	if svc.Image != "world-game-shard" {
		t.Fatalf("expected shared image %q, got %q", "world-game-shard", svc.Image)
	}

	if !slices.Contains(svc.Env, "CARDINAL_SHARD_ID=game-2") {
		t.Fatalf("expected CARDINAL_SHARD_ID to use instance ID, got %#v", svc.Env)
	}
	// Every instance of a pool keeps a journal of its own, where the env says it is.
	if !slices.Equal(svc.Binds, []string{"world-game-2-shard-journal:/journal"}) {
		t.Fatalf("expected the instance's journal volume at /journal, got %#v", svc.Binds)
	}

	if !slices.Contains(svc.Env, "CARDINAL_JOURNAL_DIR=/journal") {
		t.Fatalf("expected CARDINAL_JOURNAL_DIR to be the volume's mount point, got %#v", svc.Env)
	}
	// Cardinal shards build from source through the shared applySourceBuild;
	// lock the build fields so the byte-identity refactor stays honest.
	if svc.BuildTarget != "runtime" {
		t.Fatalf("expected build target runtime, got %q", svc.BuildTarget)
	}

	if !maps.Equal(svc.BuildArgs, map[string]string{ShardPathBuildArg: "shards/game/"}) {
		t.Fatalf("unexpected build args: %#v", svc.BuildArgs)
	}

	if len(svc.Dependencies) != 2 {
		t.Fatalf("expected golang + base image dependencies, got %#v", svc.Dependencies)
	}

	if svc.Dependencies[0].Name != GoBuilderImage || svc.Dependencies[1].Name != BaseImage {
		t.Fatalf("unexpected dependency images: %#v", svc.Dependencies)
	}
}

// envMap turns KEY=VALUE pairs into a map, failing on duplicates.
func envMap(t *testing.T, env []string) map[string]string {
	t.Helper()

	out := map[string]string{}

	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := out[k]; dup {
			t.Fatalf("duplicate env %s", k)
		}

		out[k] = v
	}

	return out
}

// TestBuildCardinalEnvContract pins the env `world start` gives a shard. The
// cardinal-shard chart must render the same keys; it lives in monorepo, so nothing
// here can check that mechanically.
func TestBuildCardinalEnvContract(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		NATSURL: NatsURL("rampage"),
		Debug:   true,
		WorldToml: worldtoml.Config{
			Organization: "argus",
			Project:      "rampage",
			Services:     []worldtoml.GameService{{ID: "meta", Path: "services/meta/cmd", DB: true}},
		},
		ManagementToken: "t0k3n",
	}
	got := envMap(t, buildCardinalEnv(cfg, worldtoml.Shard{ID: "gameplay", InstanceID: "gameplay-2", TickRate: 20}))

	want := map[string]string{
		"CARDINAL_SHARD_ID":              "gameplay-2",
		"CARDINAL_PROJECT":               "rampage",
		"LOG_LEVEL":                      "info",
		"CARDINAL_SNAPSHOT_STORAGE_TYPE": "JETSTREAM",
		"CARDINAL_LISTEN":                ":8080",
		"CARDINAL_JOURNAL_DIR":           "/journal",
		"CARDINAL_AUTH_MODE":             "DEV",
		"NATS_URL":                       "nats://rampage-nats:4222",
		"DB_DSN":                         "postgres://postgres:postgres@rampage-db:5432/rampage?sslmode=disable",
		"CARDINAL_TICK_RATE":             "20",
		"CARDINAL_MODE":                  "LEADER",
		"CARDINAL_DEBUG":                 "true",
		"OTEL_EXPORTER_OTLP_ENDPOINT":    "",
		"OTEL_RESOURCE_ATTRIBUTES":       "shard.id=gameplay,service.instance.id=gameplay-2",
		"LOG_FORMAT":                     "pretty",
		"CARDINAL_MANAGEMENT_LISTEN":     "0.0.0.0:5001",
		"CARDINAL_MANAGEMENT_TOKEN":      "t0k3n",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("env mismatch:\n got %#v\nwant %#v", got, want)
	}
}

func TestBuildCardinalEnvOmitsOptionalKeys(t *testing.T) {
	t.Parallel()

	cfg := &Config{NATSURL: NatsURL("g"), WorldToml: worldtoml.Config{Organization: "o", Project: "g"}}

	got := envMap(t, buildCardinalEnv(cfg, worldtoml.Shard{ID: "a", InstanceID: "a"}))
	// Without a token the shard keeps its management listener on the container's loopback.
	for _, k := range []string{
		"CARDINAL_TICK_RATE", "OTEL_TRACE_SAMPLE_RATE", "CARDINAL_MANAGEMENT_LISTEN", "CARDINAL_MANAGEMENT_TOKEN",
	} {
		if _, ok := got[k]; ok {
			t.Fatalf("%s must be omitted when unset, got %#v", k, got)
		}
	}

	if got["CARDINAL_DEBUG"] != "false" || got["DB_DSN"] == "" || got["CARDINAL_MODE"] != "LEADER" {
		t.Fatalf("unexpected env %#v", got)
	}

	got = envMap(
		t,
		buildCardinalEnv(cfg, worldtoml.Shard{ID: "a", InstanceID: "a", Mode: "FOLLOWER", LogLevel: "debug"}),
	)
	if got["CARDINAL_MODE"] != "FOLLOWER" || got["LOG_LEVEL"] != "debug" {
		t.Fatalf("unexpected env %#v", got)
	}
}

func TestCardinalShardsBindLoopbackPorts(t *testing.T) {
	t.Parallel()

	cfg := &Config{NATSURL: NatsURL("g"), WorldToml: worldtoml.Config{
		Organization: "o", Project: "g",
		Shards: []worldtoml.Shard{{ID: "gameplay", InstanceID: "gameplay"}, {ID: "gameplay", InstanceID: "gameplay-2"}},
	}, ManagementToken: "t0k3n"}

	svcs := CardinalShards(cfg)
	if len(svcs) != 2 {
		t.Fatalf("svcs = %d", len(svcs))
	}

	// Each instance publishes its API for the edge, and its management listener for the CLI, on
	// 127.0.0.1 only.
	for i, want := range []struct{ api, management string }{{"8081", "15001"}, {"8082", "15002"}} {
		svc := svcs[i]

		b := svc.PortBindings[network.MustParsePort("8080/tcp")]
		if len(b) != 1 || b[0].HostPort != want.api || b[0].HostIP.String() != "127.0.0.1" {
			t.Fatalf("instance %d bindings = %#v", i, b)
		}

		m := svc.PortBindings[network.MustParsePort("5001/tcp")]
		if len(m) != 1 || m[0].HostPort != want.management || m[0].HostIP.String() != "127.0.0.1" {
			t.Fatalf("instance %d management bindings = %#v", i, m)
		}

		if _, exposed := svc.ExposedPorts[network.MustParsePort("5001/tcp")]; !exposed || len(svc.PortBindings) != 2 {
			t.Fatalf("instance %d ports = %#v %#v", i, svc.ExposedPorts, svc.PortBindings)
		}

		if svc.NetworkMode != "world-g" || svc.RestartPolicy.Name != "" {
			t.Fatalf("instance %d host config = %#v", i, svc.HostConfig)
		}

		if svc.Labels[RoleLabel] != RoleShard || svc.Labels[ShardIDLabel] != "gameplay" ||
			svc.Labels[ProjectLabel] != "g" {
			t.Fatalf("instance %d labels = %#v", i, svc.Labels)
		}
	}

	if svcs[1].Labels[InstanceLabel] != "gameplay-2" {
		t.Fatal("instance label")
	}
}

func TestShardBuildServicesDedupesAndFilters(t *testing.T) {
	t.Parallel()

	cfg := &Config{WorldToml: worldtoml.Config{
		Project: "g",
		Shards: []worldtoml.Shard{
			{ID: "game", InstanceID: "game", Path: "shards/game"},
			{ID: "game", InstanceID: "game-2", Path: "shards/game"},
			{ID: "lobby", InstanceID: "lobby", Path: "shards/lobby"},
		},
	}}

	all := ShardBuildServices(cfg)
	if len(all) != 2 || all[0].Image != "g-game-shard" || all[1].Image != "g-lobby-shard" {
		t.Fatalf("ShardBuildServices(all) = %#v", all)
	}

	filtered := ShardBuildServices(cfg, "lobby")
	if len(filtered) != 1 || filtered[0].Image != "g-lobby-shard" {
		t.Fatalf("ShardBuildServices(lobby) = %#v", filtered)
	}

	if none := ShardBuildServices(cfg, "missing"); len(none) != 0 {
		t.Fatalf("ShardBuildServices(missing) = %#v, want empty", none)
	}
}

func TestNATSAndProjectDBArePerProject(t *testing.T) {
	t.Parallel()

	cfg := &Config{WorldToml: worldtoml.Config{Project: "g"}}

	n := NATS(cfg)
	if n.Name != "g-nats" || n.ReadyURL != "http://127.0.0.1:8222/healthz" || n.Healthcheck != nil ||
		n.NetworkMode != "world-g" {
		t.Fatalf("nats = %#v", n)
	}

	if !slices.Equal(n.Binds, []string{"g-nats-data:/data"}) || !slices.Contains(n.Cmd, "-js") {
		t.Fatalf("nats store = %#v %#v", n.Binds, n.Cmd)
	}

	db := ProjectDBService(cfg)
	if db.Name != "g-db" || db.Healthcheck == nil || db.NetworkMode != "world-g" || db.Labels[RoleLabel] != RoleDB {
		t.Fatalf("db = %#v", db)
	}

	if !slices.Equal(db.Binds, []string{"g-db-data:/var/lib/postgresql"}) {
		t.Fatalf("db binds = %#v", db.Binds)
	}
}

// TestBuildCardinalEnvArgusAuth locks the ARGUS pair: a local world can then be
// played with the same Argus accounts a hosted one uses.
func TestBuildCardinalEnvArgusAuth(t *testing.T) {
	t.Parallel()

	cfg := &Config{NATSURL: NatsURL("g"), WorldToml: worldtoml.Config{
		Organization: "o", Project: "g",
		Auth: worldtoml.Auth{Mode: worldtoml.AuthModeArgus, URL: "https://api.argus.dev"},
	}}
	got := envMap(t, buildCardinalEnv(cfg, worldtoml.Shard{ID: "a", InstanceID: "a"}))
	// The engine refuses to start an ARGUS shard without the game ID the tokens are issued for.
	if got["CARDINAL_ARGUS_AUTH_GAME_ID"] != "o/g" {
		t.Fatalf("CARDINAL_ARGUS_AUTH_GAME_ID = %q, want o/g (<organization>/<project>)",
			got["CARDINAL_ARGUS_AUTH_GAME_ID"])
	}

	if got["CARDINAL_AUTH_MODE"] != "ARGUS" || got["CARDINAL_ARGUS_AUTH_URL"] != "https://api.argus.dev" {
		t.Fatalf("argus env = %#v", got)
	}
}

// An unparsed config (MCP reads by project name) must still produce a mode the shard accepts.
func TestBuildCardinalEnvDefaultsToDevAuth(t *testing.T) {
	t.Parallel()

	cfg := &Config{NATSURL: NatsURL("g"), WorldToml: worldtoml.Config{Organization: "o", Project: "g"}}

	got := envMap(t, buildCardinalEnv(cfg, worldtoml.Shard{ID: "a", InstanceID: "a"}))
	if got["CARDINAL_AUTH_MODE"] != "DEV" {
		t.Fatalf("auth mode = %q, want DEV", got["CARDINAL_AUTH_MODE"])
	}

	if _, ok := got["CARDINAL_ARGUS_AUTH_URL"]; ok {
		t.Fatalf("DEV must not carry an argus URL: %#v", got)
	}
}

// Docker treats bare "host", "bridge" and "none" as built-in network modes rather
// than user networks. Host mode ignores PortBindings, so a project with that name
// would publish every shard, NATS and Postgres on all interfaces instead of 127.0.0.1.
func TestNetworkNameNeverCollidesWithDockerBuiltins(t *testing.T) {
	t.Parallel()

	for _, project := range []string{"host", "bridge", "none"} {
		if got := NetworkName(project); got == project {
			t.Fatalf("project %q yields network mode %q, Docker's built-in", project, got)
		}
	}

	if got := NetworkName("rampage"); got != "world-rampage" {
		t.Fatalf("NetworkName(rampage) = %q, want world-rampage", got)
	}
}
