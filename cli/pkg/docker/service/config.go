package service

import (
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

type Config struct {
	RootDir   string
	NATSURL   string
	Debug     bool
	WorldToml worldtoml.Config
	// ManagementToken is the bearer token of the management listeners of the shard containers
	// this run creates (NewManagementToken). The containers keep it in their environment, where
	// later CLI runs read it. Empty leaves each shard's listener on its container's loopback.
	ManagementToken string
}
