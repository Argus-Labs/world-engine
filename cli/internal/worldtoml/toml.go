// Package worldtoml loads, validates and edits world.toml project files.
package worldtoml

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/argus-labs/world-engine/world"

	"github.com/argus-labs/world-engine/cli/internal/dnslabel"
)

func LoadFile(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	return Load(f)
}

// LoadDir loads the world.toml in dir.
func LoadDir(dir string) (Config, error) {
	return LoadFile(filepath.Join(dir, FileName))
}

func Load(r io.Reader) (Config, error) {
	var cfg Config

	dec := toml.NewDecoder(r)

	// Decode and capture metadata so we can warn about unknown/unused keys.
	md, err := dec.Decode(&cfg)
	if err != nil {
		return cfg, fmt.Errorf("decode toml: %w", err)
	}

	if u := md.Undecoded(); len(u) > 0 {
		keys := make([]string, 0, len(u))
		for _, k := range u {
			keys = append(keys, k.String())
		}

		cfg.UnknownKeys = keys
	}

	if err := validate(&cfg); err != nil {
		return cfg, err
	}

	return cfg, nil
}

// WarnUnknownKeys writes a single warning line to w when world.toml contained
// keys not recognized by the schema. It is a no-op when keys is empty.
func WarnUnknownKeys(w io.Writer, keys []string) {
	if len(keys) == 0 {
		return
	}

	fmt.Fprintf(w, "warning: %s ignored unknown keys: %s\n", FileName, strings.Join(keys, ", "))
}

func validate(cfg *Config) error {
	if cfg.Organization == "" {
		return errors.New("world.toml is missing an Organization")
	}

	if cfg.Project == "" {
		return errors.New("world.toml is missing an Project")
	}

	if err := normalizeAndValidateString(&cfg.Organization, "organization"); err != nil {
		return err
	}

	if err := normalizeAndValidateCanonicalName(&cfg.Project, "project"); err != nil {
		return err
	}

	if err := validateShards(cfg); err != nil {
		return err
	}

	if err := validateServices(cfg); err != nil {
		return err
	}

	return validateAuth(&cfg.Auth)
}

func validateShards(cfg *Config) error {
	if len(cfg.Shards) == 0 {
		return errors.New("at least one shard is required")
	}

	seen := make(map[string]bool, len(cfg.Shards))

	for i := range cfg.Shards {
		if err := validateShard(i, &cfg.Shards[i], seen); err != nil {
			return err
		}
	}

	// Expand pool_size > 1 into multiple shard entries. Naming mirrors
	// the world-shard chart: the first instance keeps the base ID, subsequent
	// instances are numbered from 2 (e.g. "game", "game-2", "game-3").
	expanded, err := expandPools(cfg.Shards)
	if err != nil {
		return err
	}

	cfg.Shards = expanded

	return nil
}

func validateShard(i int, shard *Shard, seen map[string]bool) error {
	if shard.ID == "" {
		return fmt.Errorf("shards[%d].id is required", i)
	}

	if err := normalizeAndValidateCanonicalName(&shard.ID, "shardID"); err != nil {
		return err
	}

	// Check duplicates after normalization to catch collisions like "shard 1" -> "shard1".
	if seen[shard.ID] {
		return fmt.Errorf("duplicate shard id %q at index %d", shard.ID, i)
	}

	seen[shard.ID] = true

	if shard.Path == "" {
		shard.Path = fmt.Sprintf("shards/%s/", shard.ID)
	}

	// Default pool_size: any non-positive value (zero or negative) means "run a single instance".
	if shard.PoolSize < 1 {
		shard.PoolSize = 1
	}

	if shard.PoolSize > maxShardPoolSize {
		return fmt.Errorf("shards[%d] (%s) pool_size %d exceeds maximum of %d",
			i, shard.ID, shard.PoolSize, maxShardPoolSize)
	}

	shard.LogLevel = strings.ToLower(strings.TrimSpace(shard.LogLevel))
	if shard.LogLevel == "" {
		shard.LogLevel = logLevelInfo
	} else if err := validateLogLevel(shard.LogLevel, "shard: "+shard.ID); err != nil {
		return err
	}

	// Normalize shard mode against the chart's enum so accepted values stay chart-valid.
	shard.Mode = strings.ToUpper(strings.TrimSpace(shard.Mode))
	switch shard.Mode {
	case "", ShardModeLeader, ShardModeFollower:
	default:
		return fmt.Errorf("shards[%d] (%s) mode %q must be %s or %s",
			i, shard.ID, shard.Mode, ShardModeLeader, ShardModeFollower)
	}

	if err := validatePath(shard.Path); err != nil {
		return err
	}

	if shard.TickRate < 0 {
		return fmt.Errorf("shards[%d].tick_rate must be non-negative", i)
	}

	// The shard's host refuses a rate whose tick has no interval at boot: refuse it here first.
	if _, err := world.TickInterval(int(shard.TickRate)); err != nil {
		return fmt.Errorf("shards[%d].tick_rate: %w", i, err)
	}

	return validateShardResources(i, shard.Resources)
}

func validateShardResources(i int, r *ShardResources) error {
	if r == nil {
		return nil
	}

	if r.Requests.CPU < 1 || r.Requests.Memory < 1 {
		return fmt.Errorf(
			"shards[%d].resources.requests.cpu and .memory must each be >= 1 (got cpu=%d, memory=%d)",
			i, r.Requests.CPU, r.Requests.Memory)
	}

	if r.Limits.CPU < 1 || r.Limits.Memory < 1 {
		return fmt.Errorf(
			"shards[%d].resources.limits.cpu and .memory must each be >= 1 (got cpu=%d, memory=%d)",
			i, r.Limits.CPU, r.Limits.Memory)
	}

	if r.Limits.CPU < r.Requests.CPU {
		return fmt.Errorf(
			"shards[%d].resources.limits.cpu (%d) must be >= requests.cpu (%d)",
			i, r.Limits.CPU, r.Requests.CPU)
	}

	if r.Limits.Memory < r.Requests.Memory {
		return fmt.Errorf(
			"shards[%d].resources.limits.memory (%d) must be >= requests.memory (%d)",
			i, r.Limits.Memory, r.Requests.Memory)
	}

	return nil
}

// validateServices validates the [[services]] section. Unlike shards there is no
// pool expansion or defaulting.
func validateServices(cfg *Config) error {
	seen := make(map[string]bool, len(cfg.Services))
	configDBSeen := false

	for i := range cfg.Services {
		if err := validateService(i, &cfg.Services[i], seen, &configDBSeen); err != nil {
			return err
		}
	}

	return nil
}

func validateService(i int, svc *GameService, seen map[string]bool, configDBSeen *bool) error {
	if svc.ID == "" {
		return fmt.Errorf("services[%d].id is required", i)
	}

	if err := normalizeAndValidateCanonicalName(&svc.ID, "serviceID"); err != nil {
		return err
	}

	if seen[svc.ID] {
		return fmt.Errorf("duplicate service id %q at index %d", svc.ID, i)
	}

	seen[svc.ID] = true

	// Exactly one of image (pulled) or path (built from source) must be set.
	if (svc.Image == "") == (svc.Path == "") {
		return fmt.Errorf("services[%d] (%s) must set exactly one of image or path", i, svc.ID)
	}

	// config_db (the shared project DB) and db (a consumer of that DB) are
	// mutually exclusive: a single service cannot both provide and consume it.
	if svc.ConfigDB && svc.DB {
		return fmt.Errorf("services[%d] (%s) cannot set both config_db and db", i, svc.ID)
	}

	if svc.ConfigDB {
		if err := validateConfigDBService(i, svc, *configDBSeen); err != nil {
			return err
		}

		*configDBSeen = true
	}

	return validateServiceRuntime(i, svc)
}

func validateServiceRuntime(i int, svc *GameService) error {
	// Docker requires the healthcheck Test array's first element to be CMD,
	// CMD-SHELL, or NONE; reject others here rather than failing cryptically at
	// container creation.
	if len(svc.Healthcheck) > 0 {
		switch svc.Healthcheck[0] {
		case "CMD", "CMD-SHELL", "NONE":
		default:
			return fmt.Errorf(
				"services[%d] (%s) healthcheck[0] must be CMD, CMD-SHELL, or NONE, got %q",
				i, svc.ID, svc.Healthcheck[0],
			)
		}
	}

	if svc.Path != "" {
		if err := validatePath(svc.Path); err != nil {
			return err
		}
	}

	for _, port := range svc.Ports {
		if port < 1 || port > 65535 {
			return fmt.Errorf("services[%d] (%s) port %d must be between 1 and 65535", i, svc.ID, port)
		}
	}

	if svc.Volume != "" && !strings.HasPrefix(svc.Volume, "/") {
		return fmt.Errorf("services[%d] (%s) volume must be an absolute container path", i, svc.ID)
	}

	return nil
}

// validateConfigDBService enforces the single-database-per-project invariants on a
// config_db [[services]] entry.
func validateConfigDBService(i int, svc *GameService, configDBSeen bool) error {
	if configDBSeen {
		return fmt.Errorf(
			"services[%d] (%s) declares config_db but another config_db service already exists; "+
				"only one database per project is allowed",
			i, svc.ID,
		)
	}

	if len(svc.Ports) > 1 {
		return fmt.Errorf(
			"services[%d] (%s) config_db must declare at most one port (the Postgres port), got %d",
			i, svc.ID, len(svc.Ports),
		)
	}
	// config_db is a stock Postgres listening on 5432 in-network; a declared
	// port publishes that same port to the host, so it must be 5432 (or be
	// omitted) or the DSN and the host binding would diverge.
	if len(svc.Ports) == 1 && svc.Ports[0] != 5432 {
		return fmt.Errorf(
			"services[%d] (%s) config_db port must be 5432 (the Postgres port), got %d",
			i, svc.ID, svc.Ports[0],
		)
	}
	// The config_db is an auto-provisioned, pulled Postgres image; it
	// cannot be built from source.
	if svc.Path != "" {
		return fmt.Errorf("services[%d] (%s) config_db must use image, not path", i, svc.ID)
	}

	return nil
}

func expandPools(shards []Shard) ([]Shard, error) {
	total := 0
	for _, s := range shards {
		total += s.PoolSize
	}
	// Guard the pre-allocation: reject an oversized total before make(), so a
	// sum of many individually-valid pool sizes (or a future caller that skips
	// validate) cannot reintroduce the fatal runtime out-of-memory below.
	if total > maxExpandedInstances {
		return nil, fmt.Errorf("total expanded shard instances %d exceeds maximum of %d; "+
			"reduce pool_size across shards", total, maxExpandedInstances)
	}

	expanded := make([]Shard, 0, total)
	// final instance ID -> shard ID that produced it. Lets us name both
	// sides when a pool_size expansion collides with another shard's instance ID.
	source := make(map[string]string, total)

	for _, s := range shards {
		baseID := s.ID
		for r := 1; r <= s.PoolSize; r++ {
			entry := s

			instanceID := baseID
			if r > 1 {
				instanceID = fmt.Sprintf("%s-%d", baseID, r)
			}
			// The base shard ID was already validated as a DNS-1123 label, but
			// the "-2", "-3" suffix appended above can push the instance ID past
			// dnslabel.MaxLength. Reject it here so the expanded ID the chart and
			// Docker consume is always label-safe.
			if len(instanceID) > dnslabel.MaxLength {
				return nil, fmt.Errorf(
					"shard instance id %q exceeds the %d-character DNS-1123 label limit"+
						" (from shard %q with pool_size %d); shorten the shard id or reduce pool_size",
					instanceID, dnslabel.MaxLength, baseID, s.PoolSize,
				)
			}

			entry.PoolSize = 1

			entry.InstanceID = instanceID
			if prev, ok := source[entry.InstanceID]; ok {
				return nil, fmt.Errorf(
					"shard instance id %q is produced by both %q and %q; rename a shard or reduce pool_size",
					entry.InstanceID, prev, baseID,
				)
			}

			source[entry.InstanceID] = baseID
			expanded = append(expanded, entry)
		}
	}

	return expanded, nil
}
