package worldtoml

import (
	"iter"
	"strings"
)

const FileName = "world.toml"

type Config struct {
	Organization string        `toml:"organization" json:"organization"`
	Project      string        `toml:"project"      json:"project"`
	Auth         Auth          `toml:"auth"         json:"auth"`
	Clients      Clients       `toml:"clients"      json:"clients"`
	Shards       []Shard       `toml:"shards"       json:"shards"`
	Services     []GameService `toml:"services"     json:"services"`

	// UnknownKeys holds any TOML keys ignored while decoding world.toml.
	// Populated by [Load] so command boundaries can warn once without side effects
	// inside library calls.
	UnknownKeys []string `toml:"-" json:"-"`
}

// Clients declares optional binding destinations relative to world.toml.
type Clients struct {
	TypeScript string `toml:"typescript,omitempty" json:"typescript,omitempty"`
	CSharp     string `toml:"csharp,omitempty"     json:"csharp,omitempty"`
}

// Auth configures player authentication for world dev and world start.
type Auth struct {
	// Mode is AuthModeArgus (validate Argus Auth game tokens) or AuthModeDev (trust the
	// dev header). validate sets it to AuthModeDev when world.toml leaves it out.
	Mode string `toml:"mode,omitempty" json:"mode,omitempty"`

	// URL is the Argus Auth service as the shards reach it. Required for AuthModeArgus;
	// ignored for AuthModeDev, so switching modes doesn't mean deleting it.
	URL string `toml:"url,omitempty" json:"url,omitempty"`
}

// PlayerAuthEnv yields the authentication settings of a validated project.
// Callers add the environment prefix used by the target runtime.
func (c Config) PlayerAuthEnv() iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		mode := c.Auth.Mode
		if mode == "" {
			mode = AuthModeDev
		}

		if !yield("AUTH_MODE", strings.ToUpper(mode)) || mode != AuthModeArgus {
			return
		}

		if yield("ARGUS_AUTH_URL", c.Auth.URL) {
			yield("ARGUS_AUTH_GAME_ID", c.Organization+"/"+c.Project)
		}
	}
}

// Shard modes accepted in world.toml, matching the chart's values.schema.json enum.
const (
	ShardModeLeader   = "LEADER"
	ShardModeFollower = "FOLLOWER"
)

// Shard auth modes for the [auth] section.
const (
	AuthModeDev   = "dev"
	AuthModeArgus = "argus"
)

// Pool size limits. pool_size expands a shard 1:N into N instances and
// expandPools pre-allocates a slice and map sized by the sum of pool sizes, so
// an unbounded value (e.g. a typo like 100000000000) fatals the process with a
// runtime out-of-memory inside make() before validate can return a normal
// config error. These caps keep the pre-allocation modest and turn an
// oversized value into a field-naming error. They are deliberate over-estimates
// for a local dev CLI (world start, the debugger).
const (
	// maxShardPoolSize is the largest pool_size accepted for a single shard.
	maxShardPoolSize = 100
	// maxExpandedInstances is the largest total expanded instance count across
	// all shards; it bounds the expandPools pre-allocation so a sum of many
	// individually-valid pool sizes, or a future caller that skips validate,
	// cannot reintroduce the fatal allocation.
	maxExpandedInstances = 1024
)

type Shard struct {
	ID         string `toml:"id"                    json:"id"`
	LogLevel   string `toml:"log_level,omitempty"   json:"logLevel,omitempty"`
	EnableOTEL bool   `toml:"enable_otel,omitempty" json:"enableOtel,omitempty"`
	// Path is the shard's Go main package directory relative to world.toml.
	// Must be a local relative path inside the project directory (no absolute
	// paths or ".." traversal); defaults to "shards/<id>/".
	Path     string `toml:"path,omitempty"      json:"path,omitempty"`
	PoolSize int    `toml:"pool_size,omitempty" json:"poolSize,omitempty"`

	// TickRate is the game-loop frequency in Hz. Optional.
	TickRate int32 `toml:"tick_rate,omitempty" json:"tickRate,omitempty"`

	// Mode is the shard mode, LEADER (the default) or FOLLOWER, matching the
	// chart's values.schema.json enum. Case-insensitive; normalized on load.
	Mode string `toml:"mode,omitempty" json:"mode,omitempty"`

	// Resources is the per-instance CPU + memory request/limit pair.
	// Optional. Nil means "use translator default."
	Resources *ShardResources `toml:"resources,omitempty" json:"resources,omitempty"`

	// InstanceID is the runtime shard instance ID after pool expansion. Pooled
	// replicas keep ID as the logical world.toml shard ID and get suffixed
	// InstanceIDs such as "game-2". Set during validation, not part of the schema.
	InstanceID string `toml:"-" json:"-"`
}

// ShardResources is the requests + limits pair, mirroring the shard chart's resources.
type ShardResources struct {
	Requests ShardResourceValues `toml:"requests" json:"requests"`
	Limits   ShardResourceValues `toml:"limits"   json:"limits"`
}

// ShardResourceValues uses milliCPU for CPU and MiB for Memory.
type ShardResourceValues struct {
	CPU    int32 `toml:"cpu"    json:"cpu"`
	Memory int32 `toml:"memory" json:"memory"`
}

// GameService is an auxiliary [[services]] container run alongside the shards by
// the docker backend (e.g. postgres, a headless service). Exactly one of Image
// (pulled) or Path (built from project Go source) is set. Ignored by k8s.
type GameService struct {
	ID    string `toml:"id"              json:"id"`
	Image string `toml:"image,omitempty" json:"image,omitempty"`
	// Path is the service's Go main package directory relative to world.toml.
	// Must be a local relative path inside the project directory (no absolute
	// paths or ".." traversal).
	Path        string            `toml:"path,omitempty"        json:"path,omitempty"`
	Env         map[string]string `toml:"env,omitempty"         json:"env,omitempty"`
	Ports       []int             `toml:"ports,omitempty"       json:"ports,omitempty"`       // host port == container port
	Volume      string            `toml:"volume,omitempty"      json:"volume,omitempty"`      // container mount path for a named volume
	Healthcheck []string          `toml:"healthcheck,omitempty" json:"healthcheck,omitempty"` // docker healthcheck Test array

	// ConfigDB marks the config database shards read game config from; the docker
	// backend derives DB_DSN from it and injects it into every shard's env.
	ConfigDB bool `toml:"config_db,omitempty" json:"config_db,omitempty"`

	// DB opts this source-built service into the project database (one DB per
	// project, shared by all shards and services). The docker backend
	// auto-provisions a single "{project}-db" Postgres (unless a config_db service
	// already provides one) and injects its DSN as DB_DSN. An explicit env wins.
	DB bool `toml:"db,omitempty" json:"db,omitempty"`
}

// IsBuiltFromSource reports whether the service builds from project Go source
// (Path set) vs. running a pulled image (Image set). validate guarantees exactly
// one is set.
func (g GameService) IsBuiltFromSource() bool { return g.Path != "" }
