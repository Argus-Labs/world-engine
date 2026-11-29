// Package worldstatus holds the status and log shapes shared by the local Docker
// runtime (cli/pkg/local) and the readers above it, so
// commands and MCP tools see one model.
package worldstatus

import "time"

// PoolStatus is one world.toml shard pool.
type PoolStatus struct {
	ShardID   string
	PoolSize  int32
	Image     string // image ref the instances run
	Phase     string // Running, Partial, Stopped, NotDeployed
	Instances []InstanceStatus
}

// InstanceStatus is one pool instance (a container locally).
type InstanceStatus struct {
	Name         string // instance id, e.g. "gameplay-2"
	Runtime      string // container name
	Phase        string // container status
	Ready        bool
	RestartCount int32
	Age          string
}

// LogLine is one shard log line.
type LogLine struct {
	ShardID      string // pool id
	InstanceName string
	Source       string // container name
	Timestamp    string
	Line         string
}

// LogsOpts selects what StreamShardLogs / StreamContainerLogs tails.
type LogsOpts struct {
	InstanceNames []string
	TailLines     int32
	FollowWindow  time.Duration // stop following after this long; 0 follows until ctx ends
	// MissingIsError ends a local single-container stream with local.ErrContainerNotFound
	// instead of treating a missing container as an empty stream.
	MissingIsError bool
}
