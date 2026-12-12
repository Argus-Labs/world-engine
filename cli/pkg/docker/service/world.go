package service

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

const (
	// WorldPort is the ConnectRPC port inside every shard container.
	WorldPort = 8080
	// ShardHostPortBase is the host port of the first shard instance; instance i gets base+i on 127.0.0.1.
	ShardHostPortBase = 8081

	// DBDSNEnvVar carries the project Postgres DSN into shards and services.
	DBDSNEnvVar = "DB_DSN"

	projectDBImage = "postgres:18"

	defaultConfigDBPort = 5432

	configDBUser     = "postgres"
	configDBPassword = "postgres"

	// Local-only env the world-shard chart does not render.
	localLogFormat = "LOG_FORMAT=pretty"

	defaultLogLevel = "info"
	// defaultMode is the chart's values.yaml default (the chart omits CARDINAL_MODE when mode is empty).
	defaultMode = "LEADER"
	// snapshotStorageType is JETSTREAM so state survives a container restart and reload --purge has
	// a bucket to wipe; the chart defaults to NOP and hosted values choose per environment.
	// Only a shard of the first Cardinal (world-engine up to v0.18) reads it.
	snapshotStorageType = "JETSTREAM"

	// shardJournalDir is where a shard on the World host keeps its journal inside the
	// container. It is a named volume per instance (ShardJournalVolumeName), so the state
	// survives the container being recreated and reload --purge has a volume to wipe.
	// A shard of the first Cardinal leaves it empty.
	shardJournalDir = "/journal"
)

// WorldShards returns one Service per pool-expanded instance, host port ShardHostPortBase+i.
func WorldShards(cfg *Config) []Service {
	services := make([]Service, 0, len(cfg.WorldToml.Shards))
	for i, sc := range cfg.WorldToml.Shards {
		services = append(services, WorldFromShard(cfg, sc, ShardHostPort(i)))
	}

	return services
}

// ShardBuildServices returns one Service per unique shard image in world.toml order.
// When shardIDs is non-empty, only shards whose logical ID is in shardIDs are included.
func ShardBuildServices(cfg *Config, shardIDs ...string) []Service {
	var want map[string]struct{}
	if len(shardIDs) > 0 {
		want = make(map[string]struct{}, len(shardIDs))
		for _, id := range shardIDs {
			want[id] = struct{}{}
		}
	}

	seen := make(map[string]struct{}, len(cfg.WorldToml.Shards))
	out := make([]Service, 0, len(cfg.WorldToml.Shards))

	for i, sh := range cfg.WorldToml.Shards {
		if want != nil {
			if _, ok := want[sh.ID]; !ok {
				continue
			}
		}

		if _, dup := seen[sh.ID]; dup {
			continue
		}

		seen[sh.ID] = struct{}{}
		out = append(out, WorldFromShard(cfg, sh, ShardHostPort(i)))
	}

	return out
}

// ShardHostPort is the 127.0.0.1 port of the i-th instance in world.toml order.
func ShardHostPort(i int) int { return ShardHostPortBase + i }

// WorldShardContainerName is "<project>-<instance>-shard".
func WorldShardContainerName(project, instanceID string) string {
	return fmt.Sprintf("%s-%s-shard", project, instanceID)
}

// WorldShardImageName is "<project>-<shard>-shard"; one image per pool.
func WorldShardImageName(project, shardID string) string {
	return fmt.Sprintf("%s-%s-shard", project, shardID)
}

// ShardJournalVolumeName is "<project>-<instance>-shard-journal", the named volume that holds
// one instance's journal; reload --purge and purge remove it.
func ShardJournalVolumeName(project, instanceID string) string {
	return WorldShardContainerName(project, instanceID) + "-journal"
}

// WorldFromShard builds the container for one shard instance. RestartPolicy is
// "no" so a crash stays visible in docker ps and world logs.
func WorldFromShard(cfg *Config, shard worldtoml.Shard, hostPort int) Service {
	project := cfg.WorldToml.Project
	tcp := network.MustParsePort(strconv.Itoa(WorldPort) + "/tcp")
	labels := Labels(project, RoleShard, shard.ID, shard.InstanceID)
	labels[OrgLabel] = cfg.WorldToml.Organization
	svc := Service{
		Name:         WorldShardContainerName(project, shard.InstanceID),
		Image:        WorldShardImageName(project, shard.ID),
		Env:          buildWorldEnv(cfg, shard),
		ExposedPorts: getExposedPorts([]int{WorldPort}),
		Labels:       labels,
		PortBindings: network.PortMap{tcp: loopbackBinding(hostPort)},
		NetworkMode:  container.NetworkMode(NetworkName(project)),
		Binds:        []string{ShardJournalVolumeName(project, shard.InstanceID) + ":" + shardJournalDir},
	}
	applySourceBuild(&svc, shard.Path)

	return svc
}

func applySourceBuild(out *Service, shardPath string) {
	out.BuildTarget = "runtime"
	out.BuildArgs = map[string]string{ShardPathBuildArg: shardPath}
	out.Dependencies = []Service{
		{Name: GoBuilderImage, Image: GoBuilderImage},
		{Name: BaseImage, Image: BaseImage},
	}
}

// buildWorldEnv is the local side of the chart contract: the same keys and values
// the world-shard chart renders for a local world, plus localLogFormat.
// The chart lives in monorepo (infra/k8s/apps/cardinal-shard); keep the two in step.
//
// One environment serves both runtimes, and each ignores the other's keys. A shard on the
// World host (host.Main) reads the WORLD_* keys: it serves on WORLD_LISTEN, ":5000" unless
// told, and keeps its state in WORLD_JOURNAL_DIR. A shard of the first Cardinal (world-engine
// up to v0.18) reads the CARDINAL_* keys, always serves on WorldPort and snapshots to
// JetStream. The settings both read are set under both prefixes. The chart does not render
// the WORLD_* keys yet.
func buildWorldEnv(cfg *Config, shard worldtoml.Shard) []string {
	logLevel := shard.LogLevel
	if logLevel == "" {
		logLevel = defaultLogLevel
	}

	mode := shard.Mode
	if mode == "" {
		mode = defaultMode
	}

	env := []string{
		"LOG_LEVEL=" + logLevel,
		"WORLD_LISTEN=:" + strconv.Itoa(WorldPort),
		"WORLD_JOURNAL_DIR=" + shardJournalDir,
		"CARDINAL_SNAPSHOT_STORAGE_TYPE=" + snapshotStorageType,
		"CARDINAL_MODE=" + mode,
		"NATS_URL=" + cfg.NATSURL,
		DBDSNEnvVar + "=" + ShardDBDSN(cfg.WorldToml),
	}
	both := func(key, value string) {
		env = append(env, "WORLD_"+key+"="+value, "CARDINAL_"+key+"="+value)
	}

	both("SHARD_ID", shard.InstanceID)
	both("PROJECT", cfg.WorldToml.Project)
	both("AUTH_MODE", shardAuthModeEnv(cfg.WorldToml))
	// An argus world validates real Argus Auth tokens, so it can be played with the
	// same accounts as a hosted one. The game ID is the token audience the engine
	// requires in this mode; "<organization>/<project>" is how Argus Auth names a game
	// and what rampage derives when the variable is unset.
	if shardAuthMode(cfg.WorldToml) == worldtoml.AuthModeArgus {
		both("ARGUS_AUTH_URL", cfg.WorldToml.Auth.URL)
		both("ARGUS_AUTH_GAME_ID", cfg.WorldToml.Organization+"/"+cfg.WorldToml.Project)
	}

	if shard.TickRate > 0 {
		both("TICK_RATE", strconv.Itoa(int(shard.TickRate)))
	}

	both("DEBUG", strconv.FormatBool(cfg.Debug))

	return append(env,
		"OTEL_EXPORTER_OTLP_ENDPOINT=",
		fmt.Sprintf("OTEL_RESOURCE_ATTRIBUTES=shard.id=%s,service.instance.id=%s", shard.ID, shard.InstanceID),
		localLogFormat,
	)
}

// shardAuthMode is the world's auth mode. world.toml validation defaults it to dev;
// callers that build a Config without parsing one (MCP reads by project name) get the
// same default rather than an empty value the shard would reject.
func shardAuthMode(worldToml worldtoml.Config) string {
	if worldToml.Auth.Mode == "" {
		return worldtoml.AuthModeDev
	}

	return worldToml.Auth.Mode
}

// shardAuthModeEnv is the WORLD_AUTH_MODE and CARDINAL_AUTH_MODE value: both runtimes and the
// chart's schema spell the modes in upper case, world.toml in lower.
func shardAuthModeEnv(worldToml worldtoml.Config) string {
	return strings.ToUpper(shardAuthMode(worldToml))
}

func ProjectDBContainerName(project string) string {
	return project + "-db"
}

// hasConfigDBService reports whether world.toml declares a config_db service
// (the legacy, hand-declared project DB).
func hasConfigDBService(worldToml worldtoml.Config) bool {
	for _, svc := range worldToml.Services {
		if svc.ConfigDB {
			return true
		}
	}

	return false
}

// NeedsAutoProjectDB reports whether world start runs the shared "<project>-db"
// Postgres. It does for every project, matching the chart (which always renders
// DB_DSN), unless a config_db [[service]] brings its own database.
func NeedsAutoProjectDB(worldToml worldtoml.Config) bool {
	return !hasConfigDBService(worldToml)
}

// ShardDBDSN is every shard's (and db = true service's) DB_DSN: the config_db
// service when declared, else "<project>-db". Never "".
func ShardDBDSN(worldToml worldtoml.Config) string {
	if dsn := configDBDSN(worldToml); dsn != "" {
		return dsn
	}

	return autoProjectDBDSN(worldToml.Project)
}

func autoProjectDBDSN(project string) string {
	addr := net.JoinHostPort(ProjectDBContainerName(project), strconv.Itoa(defaultConfigDBPort))

	return fmt.Sprintf(
		"postgres://%s:%s@%s/%s?sslmode=disable",
		configDBUser, configDBPassword, addr, project,
	)
}

// configDBDSN returns the DSN of the first config_db [[services]] entry, or "".
// Credentials/database are world-cli defaults (not read from world.toml); host is
// the service container name and port is the in-network Postgres port (5432).
func configDBDSN(worldToml worldtoml.Config) string {
	for _, svc := range worldToml.Services {
		if !svc.ConfigDB {
			continue
		}
		// The DSN connects in-network to the container's Postgres port (5432), not
		// any host-published port; validateServices pins a declared config_db port to
		// 5432, so the host binding and the DSN stay consistent.
		host := GameServiceContainerName(worldToml.Project, svc.ID)

		return fmt.Sprintf(
			"postgres://%s:%s@%s/%s?sslmode=disable",
			configDBUser,
			configDBPassword,
			net.JoinHostPort(host, strconv.Itoa(defaultConfigDBPort)),
			worldToml.Project,
		)
	}

	return ""
}
