package service

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

const (
	// CardinalPort is the ConnectRPC port inside every shard container.
	CardinalPort = 8080
	// ShardHostPortBase is the host port of the first shard instance; instance i gets base+i on 127.0.0.1.
	ShardHostPortBase = 8081
	// ManagementPort is the management listener's port inside every shard container: a shard on
	// the Cardinal host serves its debug service and its links' operations there, never on
	// CardinalPort, which players reach through the edge.
	ManagementPort = 5001
	// ManagementHostPortBase is the host port of the first instance's management listener;
	// instance i gets base+i, on 127.0.0.1 only.
	ManagementHostPortBase = 15001

	// ManagementTokenEnvVar is the variable that carries the management listener's bearer token
	// into a shard container, where later CLI runs read it back (see docker.Client.ShardManagement).
	ManagementTokenEnvVar = "CARDINAL_MANAGEMENT_TOKEN"
	// managementListenEnvVar is where the shard binds the listener: every interface of the
	// container, which the token guards, so that the host's published port reaches it.
	managementListenEnvVar = "CARDINAL_MANAGEMENT_LISTEN"

	// DBDSNEnvVar carries the project Postgres DSN into shards and services.
	DBDSNEnvVar = "DB_DSN"

	projectDBImage = "postgres:18"

	defaultConfigDBPort = 5432

	configDBUser     = "postgres"
	configDBPassword = "postgres"

	// Local-only env the cardinal-shard chart does not render.
	localLogFormat = "LOG_FORMAT=pretty"

	defaultLogLevel = "info"
	// defaultMode is the chart's values.yaml default (the chart omits CARDINAL_MODE when mode is empty).
	defaultMode = "LEADER"
	// snapshotStorageType is JETSTREAM so state survives a container restart and reload --purge has
	// a bucket to wipe; the chart defaults to NOP and hosted values choose per environment.
	// Only a shard of the first Cardinal (world-engine up to v0.18) reads it.
	snapshotStorageType = "JETSTREAM"

	// shardJournalDir is where a shard on the Cardinal host keeps its journal inside the
	// container. It is a named volume per instance (ShardJournalVolumeName), so the state
	// survives the container being recreated and reload --purge has a volume to wipe.
	// A shard of the first Cardinal leaves it empty.
	shardJournalDir = "/journal"
)

// CardinalShards returns one Service per pool-expanded instance, host ports ShardHostPort(i) and
// ManagementHostPort(i).
func CardinalShards(cfg *Config) []Service {
	services := make([]Service, 0, len(cfg.WorldToml.Shards))
	for i, sc := range cfg.WorldToml.Shards {
		services = append(services, CardinalFromShard(cfg, sc, i))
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
		out = append(out, CardinalFromShard(cfg, sh, i))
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

// CardinalShardContainerName is "<project>-<instance>-shard".
func CardinalShardContainerName(project, instanceID string) string {
	return fmt.Sprintf("%s-%s-shard", project, instanceID)
}

// CardinalShardImageName is "<project>-<shard>-shard"; one image per pool.
func CardinalShardImageName(project, shardID string) string {
	return fmt.Sprintf("%s-%s-shard", project, shardID)
}

// ShardJournalVolumeName is "<project>-<instance>-shard-journal", the named volume that holds
// one instance's journal; reload --purge and purge remove it.
func ShardJournalVolumeName(project, instanceID string) string {
	return CardinalShardContainerName(project, instanceID) + "-journal"
}

// CardinalFromShard builds the container for the i-th shard instance in world.toml order.
// RestartPolicy is "no" so a crash stays visible in docker ps and world logs.
//
// The container publishes CardinalPort on 127.0.0.1:ShardHostPort(i), for the edge, and, when
// cfg has a management token, the management listener on 127.0.0.1:ManagementHostPort(i), for
// the CLI's debug commands, log hotkeys and MCP tools. Neither is published on another interface.
func CardinalFromShard(cfg *Config, shard worldtoml.Shard, i int) Service {
	project := cfg.WorldToml.Project
	tcp := network.MustParsePort(strconv.Itoa(CardinalPort) + "/tcp")
	labels := Labels(project, RoleShard, shard.ID, shard.InstanceID)
	labels[OrgLabel] = cfg.WorldToml.Organization
	ports := []int{CardinalPort}
	bindings := network.PortMap{tcp: loopbackBinding(ShardHostPort(i))}

	if cfg.ManagementToken != "" {
		ports = append(ports, ManagementPort)
		bindings[network.MustParsePort(strconv.Itoa(ManagementPort)+"/tcp")] = loopbackBinding(ManagementHostPort(i))
	}

	svc := Service{
		Name:         CardinalShardContainerName(project, shard.InstanceID),
		Image:        CardinalShardImageName(project, shard.ID),
		Env:          buildCardinalEnv(cfg, shard),
		ExposedPorts: getExposedPorts(ports),
		Labels:       labels,
		PortBindings: bindings,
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

// buildCardinalEnv is the local side of the chart contract: the same keys and values
// the cardinal-shard chart renders for a local world, plus localLogFormat.
// The chart lives in monorepo (infra/k8s/apps/cardinal-shard); keep the two in step.
//
// One environment serves both runtimes, and each ignores the other's keys. A shard on the
// Cardinal host (host.Main) serves on CARDINAL_LISTEN, ":5000" unless told, and keeps its state
// in CARDINAL_JOURNAL_DIR; it reads no CARDINAL_MODE and no CARDINAL_SNAPSHOT_STORAGE_TYPE. A
// shard of the first Cardinal (world-engine up to v0.18) always serves on CardinalPort and
// snapshots to JetStream. The chart does not render the host's two keys yet.
//
// With a management token in cfg, a shard on the Cardinal host binds its management listener on
// every interface of the container at ManagementPort and requires the token there: the host
// refuses a listener off the loopback interface without one. A shard binds the listener only
// with CARDINAL_DEBUG or a link that operators act on. Without a token the shard keeps the
// listener on the container's loopback interface, which nothing outside reaches.
func buildCardinalEnv(cfg *Config, shard worldtoml.Shard) []string {
	logLevel := shard.LogLevel
	if logLevel == "" {
		logLevel = defaultLogLevel
	}

	env := []string{
		"CARDINAL_SHARD_ID=" + shard.InstanceID,
		"CARDINAL_PROJECT=" + cfg.WorldToml.Project,
		"LOG_LEVEL=" + logLevel,
		"CARDINAL_SNAPSHOT_STORAGE_TYPE=" + snapshotStorageType,
		"CARDINAL_LISTEN=:" + strconv.Itoa(CardinalPort),
		"CARDINAL_JOURNAL_DIR=" + shardJournalDir,
		"CARDINAL_AUTH_MODE=" + shardAuthModeEnv(cfg.WorldToml),
		"NATS_URL=" + cfg.NATSURL,
		DBDSNEnvVar + "=" + ShardDBDSN(cfg.WorldToml),
	}
	// An argus world validates real Argus Auth tokens, so it can be played with the
	// same accounts as a hosted one. The game ID is the token audience the engine
	// requires in this mode; "<organization>/<project>" is how Argus Auth names a game
	// and what rampage derives when the variable is unset.
	if shardAuthMode(cfg.WorldToml) == worldtoml.AuthModeArgus {
		env = append(env,
			"CARDINAL_ARGUS_AUTH_URL="+cfg.WorldToml.Auth.URL,
			"CARDINAL_ARGUS_AUTH_GAME_ID="+cfg.WorldToml.Organization+"/"+cfg.WorldToml.Project,
		)
	}

	if shard.TickRate > 0 {
		env = append(env, fmt.Sprintf("CARDINAL_TICK_RATE=%d", shard.TickRate))
	}

	mode := shard.Mode
	if mode == "" {
		mode = defaultMode
	}

	env = append(env,
		"CARDINAL_MODE="+mode,
		fmt.Sprintf("CARDINAL_DEBUG=%t", cfg.Debug),
		"OTEL_EXPORTER_OTLP_ENDPOINT=",
		fmt.Sprintf("OTEL_RESOURCE_ATTRIBUTES=shard.id=%s,service.instance.id=%s", shard.ID, shard.InstanceID),
		localLogFormat,
	)

	if cfg.ManagementToken != "" {
		env = append(env,
			managementListenEnvVar+"=0.0.0.0:"+strconv.Itoa(ManagementPort),
			ManagementTokenEnvVar+"="+cfg.ManagementToken,
		)
	}

	return env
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

// shardAuthModeEnv is the CARDINAL_AUTH_MODE value: cardinal and the chart's schema
// spell the modes in upper case, world.toml in lower.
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
