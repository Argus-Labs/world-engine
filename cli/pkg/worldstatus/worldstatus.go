// Package worldstatus holds the status and log shapes shared by the local Docker
// runtime (cli/pkg/local) and the CLI.
package worldstatus

// PoolStatus is one world.toml shard pool.
type PoolStatus struct {
	ShardID   string           `json:"shard_id"`
	PoolSize  int32            `json:"pool_size"`
	Image     string           `json:"image"` // image ref the instances run
	Phase     string           `json:"phase"` // Running, Partial, Stopped, NotDeployed
	Instances []InstanceStatus `json:"instances"`
}

// InstanceStatus is one pool instance (a container locally).
type InstanceStatus struct {
	Name         string `json:"name"`    // instance id, e.g. "gameplay-2"
	Runtime      string `json:"runtime"` // container name
	Phase        string `json:"phase"`   // container status
	Ready        bool   `json:"ready"`
	RestartCount int32  `json:"restart_count"`
	Age          string `json:"age"`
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
	Follow        bool // Keep streaming after the initial tail until cancellation.
	// MissingIsError ends a log request with local.ErrContainerNotFound
	// instead of treating a missing container as an empty stream.
	MissingIsError bool
}
