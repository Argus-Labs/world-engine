package service

import (
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

type Config struct {
	RootDir   string
	NATSURL   string
	Debug     bool
	WorldToml worldtoml.Config
	// LDFlags is passed to go build -ldflags for every source-built image; empty leaves the build unchanged.
	LDFlags string
}
