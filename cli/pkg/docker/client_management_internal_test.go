package docker

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

// TestShardManagementReadsWhatWorldStartGaveTheContainer: a later CLI run finds a shard's
// management listener and token in the container `world start` created, running or stopped.
// A container without them, from an older CLI, says so.
func TestShardManagementReadsWhatWorldStartGaveTheContainer(t *testing.T) {
	t.Parallel()

	cfg := &service.Config{
		WorldToml:       worldtoml.Config{Project: "demo"},
		ManagementToken: "t0k3n",
	}
	svc := service.CardinalFromShard(cfg, worldtoml.Shard{ID: "game", InstanceID: "game-2", Path: "shards/game"}, 1)

	// A stopped container keeps the bindings it was created with in its host config.
	stopped := container.InspectResponse{
		Config:     &container.Config{Env: svc.Env},
		HostConfig: &container.HostConfig{PortBindings: svc.PortBindings},
	}

	url, token, err := shardManagementFromInspect(svc.Name, stopped)
	if err != nil || url != "http://127.0.0.1:15002" || token != "t0k3n" {
		t.Fatalf("stopped container: %q %q %v", url, token, err)
	}

	// A running one has its live bindings.
	port := network.MustParsePort("5001/tcp")
	running := container.InspectResponse{
		Config: &container.Config{Env: svc.Env},
		NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{
			port: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: "15002"}},
		}},
	}

	url, token, err = shardManagementFromInspect(svc.Name, running)
	if err != nil || url != "http://127.0.0.1:15002" || token != "t0k3n" {
		t.Fatalf("running container: %q %q %v", url, token, err)
	}

	// A container from before the listener was published: no binding and no token.
	old := service.CardinalFromShard(
		&service.Config{WorldToml: cfg.WorldToml},
		worldtoml.Shard{ID: "game", InstanceID: "game"},
		0,
	)

	_, _, err = shardManagementFromInspect(old.Name, container.InspectResponse{
		Config:     &container.Config{Env: old.Env},
		HostConfig: &container.HostConfig{PortBindings: old.PortBindings},
	})
	if !errors.Is(err, ErrNoManagement) {
		t.Fatalf("old container: %v", err)
	}
}
