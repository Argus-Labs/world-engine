package service

import (
	"fmt"
	"net/netip"
	"strconv"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// LDFlagsBuildArg is the BuildArgs key whose value a Cardinal shard image build passes to
// go build -ldflags.
const LDFlagsBuildArg = "GO_LDFLAGS"

// Service represents a Docker service configuration.
type Service struct {
	container.Config
	container.HostConfig
	network.NetworkingConfig
	ocispec.Platform

	Name string
	// Dependencies are other services whose images need to be pulled before this service.
	Dependencies []Service
	// BuildTarget is the target build of the Dockerfile e.g. builder or runtime.
	BuildTarget string
	// BuildArgs are ARGs passed to the Docker build (e.g., SOURCE_PATH).
	BuildArgs map[string]string
	// ReadyURL is polled for readiness when the image has no Docker healthcheck (NATS is
	// scratch-based, so it cannot run one). It must be an HTTP endpoint: Docker's port
	// proxy accepts TCP connections before the container listens, so dialling the published
	// port reports ready immediately and proves nothing.
	ReadyURL string
}

// loopbackBinding publishes a container port on 127.0.0.1 only; nothing is reachable off-machine.
func loopbackBinding(hostPort int) []network.PortBinding {
	return []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: strconv.Itoa(hostPort)}}
}

func getExposedPorts(ports []int) network.PortSet {
	exposedPorts := make(network.PortSet)

	for _, port := range ports {
		if port < 1 || port > 65535 {
			panic(fmt.Sprintf("invalid port %d: must be between 1 and 65535", port))
		}

		tcpPort := network.MustParsePort(strconv.Itoa(port) + "/tcp")
		exposedPorts[tcpPort] = struct{}{}
	}

	return exposedPorts
}

func newPortMap(ports []int) network.PortMap {
	portMap := make(network.PortMap)

	for _, port := range ports {
		if port < 1 || port > 65535 {
			panic(fmt.Sprintf("invalid port %d: must be between 1 and 65535", port))
		}

		tcpPort := network.MustParsePort(strconv.Itoa(port) + "/tcp")
		// Loopback like every other published port: a config_db would otherwise put
		// Postgres with default credentials on the LAN.
		portMap[tcpPort] = loopbackBinding(port)
	}

	return portMap
}
