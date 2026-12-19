package service

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"strconv"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

const (
	// WorldPort is the ConnectRPC port inside every shard container.
	WorldPort = 8080
	// ShardHostPortBase is the host port of the first shard instance; instance i gets base+i on 127.0.0.1.
	ShardHostPortBase = 8081
	// ManagementPort is the management listener's port inside every shard container: a shard on
	// the World host serves its debug service and its links' operations there, never on
	// WorldPort, which players reach through the edge.
	ManagementPort = 5001
	// ManagementHostPortBase is the host port of the first instance's management listener;
	// instance i gets base+i, on 127.0.0.1 only.
	ManagementHostPortBase = 15001

	// ManagementTokenEnvVar is the variable that carries the management listener's bearer token
	// into a shard container, where later CLI runs read it back (see docker.Client.ShardManagement).
	ManagementTokenEnvVar = "WORLD_MANAGEMENT_TOKEN"
	// ManagementListenEnvVar is where the shard binds the listener: every interface of the
	// container, which the token guards, so that the host's published port reaches it.
	ManagementListenEnvVar = "WORLD_MANAGEMENT_LISTEN"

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

	// ShardSnapshotDir is where a shard on the World host keeps its snapshots inside the
	// container. It is a named volume per instance (ShardSnapshotVolumeName), so the state
	// survives the container being recreated and reload --purge has a volume to wipe.
	// A shard of the first Cardinal leaves it empty.
	ShardSnapshotDir = "/snapshots"
)

// WorldShards returns one Service per pool-expanded instance, host ports ShardHostPort(i) and
// ManagementHostPort(i).
func WorldShards(cfg *Config) []Service {
	services := make([]Service, 0, len(cfg.WorldToml.Shards))
	for i, sc := range cfg.WorldToml.Shards {
		services = append(services, WorldFromShard(cfg, sc, i))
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
		out = append(out, WorldFromShard(cfg, sh, i))
	}

	return out
}

// ShardHostPort is the 127.0.0.1 port of the i-th instance in world.toml order.
func ShardHostPort(i int) int { return ShardHostPortBase + i }

// ManagementHostPort is the 127.0.0.1 port of the i-th instance's management listener.
func ManagementHostPort(i int) int { return ManagementHostPortBase + i }

// NewManagementToken returns a random bearer token for the management listeners of the shards
// one `world start` (or reload) creates.
func NewManagementToken() string {
	var b [32]byte

	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error

	return hex.EncodeToString(b[:])
}

// WorldShardContainerName is "<project>-<instance>-shard".
func WorldShardContainerName(project, instanceID string) string {
	return fmt.Sprintf("%s-%s-shard", project, instanceID)
}

// WorldShardImageName is "<project>-<shard>-shard"; one image per pool.
func WorldShardImageName(project, shardID string) string {
	return fmt.Sprintf("%s-%s-shard", project, shardID)
}

// ShardSnapshotVolumeName is "<project>-<instance>-shard-snapshots", the named volume that holds
// one instance's snapshots; reload --purge and purge remove it.
func ShardSnapshotVolumeName(project, instanceID string) string {
	return WorldShardContainerName(project, instanceID) + "-snapshots"
}

// WorldFromShard builds the container for the i-th shard instance in world.toml order.
// RestartPolicy is "no" so a crash stays visible in docker ps and world logs.
//
// The container publishes WorldPort on 127.0.0.1:ShardHostPort(i), for the edge, and, when
// cfg has a management token, the management listener on 127.0.0.1:ManagementHostPort(i), for
// the CLI's debug commands and log hotkeys. Neither is published on another interface.
func WorldFromShard(cfg *Config, shard worldtoml.Shard, i int) Service {
	project := cfg.WorldToml.Project
	tcp := network.MustParsePort(strconv.Itoa(WorldPort) + "/tcp")
	labels := Labels(project, RoleShard, shard.ID, shard.InstanceID)
	labels[OrgLabel] = cfg.WorldToml.Organization
	ports := []int{WorldPort}
	bindings := network.PortMap{tcp: loopbackBinding(ShardHostPort(i))}

	if cfg.ManagementToken != "" {
		ports = append(ports, ManagementPort)
		bindings[network.MustParsePort(strconv.Itoa(ManagementPort)+"/tcp")] = loopbackBinding(ManagementHostPort(i))
	}

	svc := Service{
		Name:         WorldShardContainerName(project, shard.InstanceID),
		Image:        WorldShardImageName(project, shard.ID),
		Env:          buildWorldEnv(cfg, shard),
		ExposedPorts: getExposedPorts(ports),
		Labels:       labels,
		PortBindings: bindings,
		NetworkMode:  container.NetworkMode(NetworkName(project)),
		Binds:        []string{ShardSnapshotVolumeName(project, shard.InstanceID) + ":" + ShardSnapshotDir},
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
// World host (server.Main) reads the WORLD_* keys: it serves on WORLD_LISTEN, ":5000" unless
// told, and keeps its state in WORLD_SNAPSHOT_DIR. A shard of the first Cardinal (world-engine
// up to v0.18) reads the CARDINAL_* keys, always serves on WorldPort and snapshots to
// JetStream. The settings both read are set under both prefixes. The chart does not render
// the WORLD_* keys yet.
//
// With a management token in cfg, a shard on the World host binds its management listener on
// every interface of the container at ManagementPort and requires the token there: the host
// refuses a listener off the loopback interface without one. A shard binds the listener only
// with WORLD_DEBUG or a link that operators act on. Without a token the shard keeps the
// listener on the container's loopback interface, which nothing outside reaches. The first
// World has no management listener, so these keys are WORLD_* alone.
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
		"WORLD_SNAPSHOT_DIR=" + ShardSnapshotDir,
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

	for name, value := range cfg.WorldToml.PlayerAuthEnv() {
		both(name, value)
	}

	if shard.TickRate > 0 {
		both("TICK_RATE", strconv.Itoa(int(shard.TickRate)))
	}

	both("DEBUG", strconv.FormatBool(cfg.Debug))

	env = append(env,
		"OTEL_EXPORTER_OTLP_ENDPOINT=",
		fmt.Sprintf("OTEL_RESOURCE_ATTRIBUTES=shard.id=%s,service.instance.id=%s", shard.ID, shard.InstanceID),
		localLogFormat,
	)

	if cfg.ManagementToken != "" {
		env = append(env,
			ManagementListenEnvVar+"=0.0.0.0:"+strconv.Itoa(ManagementPort),
			ManagementTokenEnvVar+"="+cfg.ManagementToken,
		)
	}

	return env
}

func ProjectDBContainerName(project string) string {
	return project + "-db"
}

// hasConfigDBService reports whether world.toml declares a config_db service
// (the legacy, hand-declared project DB).
func hasConfigDBService(worldToml worldtoml.Config) bool {
	return slices.ContainsFunc(worldToml.Services, func(svc worldtoml.GameService) bool {
		return svc.ConfigDB
	})
}

// NeedsAutoProjectDB reports whether world start runs the shared "<project>-db"
// Postgres. It does for every project, matching the chart (which always renders
// DB_DSN), unless a config_db [[service]] brings its own database.
func NeedsAutoProjectDB(worldToml worldtoml.Config) bool {
	return !hasConfigDBService(worldToml)
}

// ProjectDBHostDSN formats the host-reachable Postgres URL shown in `world start` endpoints.
func ProjectDBHostDSN(hostAddr, project string) string {
	return fmt.Sprintf("postgres://%s:%s@%s/%s", configDBUser, configDBPassword, hostAddr, project)
}

func formatPostgresDSN(host, project string) string {
	addr := net.JoinHostPort(host, strconv.Itoa(defaultConfigDBPort))
	return ProjectDBHostDSN(addr, project) + "?sslmode=disable"
}

// ShardDBDSN is every shard's (and db = true service's) DB_DSN: the config_db
// service when declared, else "<project>-db". Never "".
func ShardDBDSN(worldToml worldtoml.Config) string {
	if dsn := configDBDSN(worldToml); dsn != "" {
		return dsn
	}

	return formatPostgresDSN(ProjectDBContainerName(worldToml.Project), worldToml.Project)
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
		return formatPostgresDSN(GameServiceContainerName(worldToml.Project, svc.ID), worldToml.Project)
	}

	return ""
}
