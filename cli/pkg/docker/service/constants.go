package service

// Common string values used across service configurations.
const (
	// ProjectLabel marks every container of one project; NetworkName(project) is its network.
	ProjectLabel = "world.argus.gg/project"
	// ShardIDLabel is the pool id of a shard container ("gameplay").
	ShardIDLabel = "world.argus.gg/shard-id"
	// InstanceLabel is the pool-expanded instance id ("gameplay-2"); also set on service containers.
	InstanceLabel = "world.argus.gg/instance"
	// RoleLabel is one of the Role* values; StartContainers orders containers by it.
	RoleLabel = "world.argus.gg/role"
	// OrgLabel is the world's organization, set on shard containers so readers without world.toml can address them.
	OrgLabel = "world.argus.gg/organization"

	RoleShard   = "shard"
	RoleNATS    = "nats"
	RoleDB      = "db"
	RoleService = "service"
	// RoleReplay marks the short-lived container in which `world replay` runs a shard's image on
	// its journal. It serves nothing, and is removed when the replay ends.
	RoleReplay = "replay"

	// CardinalImageLabel marks images built by `world`; purge --image prunes by it.
	CardinalImageLabel = "world-cli"
	CardinalImageValue = "cardinal"
	// CardinalImageNameLabel is the image's own name. Predates ProjectLabel, so purge
	// falls back to it to recognise images an older CLI built.
	CardinalImageNameLabel = "world-cli-image-name"
	// CardinalServiceNameLabel is the representative service the image was built for.
	CardinalServiceNameLabel = "world-cli-service-name"

	// BaseImage is the distroless runtime base for built-from-source images.
	BaseImage = "gcr.io/distroless/base-debian12"

	// GoBuilderImage is the Go toolchain build stage shared by Cardinal shards and
	// built-from-source game services. Keep the Go version in sync with .prototools
	// (go = "...").
	GoBuilderImage = "golang:1.27.4-bookworm"
)

// Build args of cardinal.Dockerfile. Each one needs a matching ARG there: BuildKit
// drops an undeclared build arg with only a warning.
const (
	ShardPathBuildArg = "SHARD_PATH"
	GoImageBuildArg   = "GO_IMAGE"
	LDFlagsBuildArg   = "GO_LDFLAGS"
)

// NetworkName is the per-project Docker bridge network. The prefix matters: bare
// "host", "bridge" and "none" are Docker's built-in network modes, and host mode
// ignores PortBindings, so a project with one of those names would publish every
// shard on all interfaces instead of loopback. It also keeps start from adopting —
// and purge from deleting — an unrelated network that happens to share the name.
func NetworkName(project string) string { return "world-" + project }

// Labels returns the common label set for a container of a project.
func Labels(project, role, shardID, instance string) map[string]string {
	l := map[string]string{ProjectLabel: project, RoleLabel: role}
	if shardID != "" {
		l[ShardIDLabel] = shardID
	}

	if instance != "" {
		l[InstanceLabel] = instance
	}

	return l
}
