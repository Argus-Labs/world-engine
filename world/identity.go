package world

import "strings"

// Identity is the verified sender of an input, or the owner of an entity. It is one of
// "p:<sub>" for a player, "s:<project.shard>" for another shard, or "host" for the host itself.
type Identity string

// HostIdentity is the identity of inputs the host process injects on its own behalf.
const HostIdentity Identity = "host"

const (
	playerPrefix = "p:"
	shardPrefix  = "s:"
)

// PlayerIdentity returns the identity of the player with the given subject.
func PlayerIdentity(sub string) Identity {
	return Identity(playerPrefix + sub)
}

// Player returns the player's subject and true when id is a player identity, or "" and false.
func (id Identity) Player() (string, bool) {
	return cutPrefix(id, playerPrefix)
}

func cutPrefix(id Identity, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(string(id), prefix)
	if !ok {
		return "", false
	}

	return rest, true
}

// IsHost reports whether id is the host's own identity.
func (id Identity) IsHost() bool {
	return id == HostIdentity
}

// kind classifies id for sender policy. An identity of no known kind matches no policy.
func (id Identity) kind() Senders {
	switch {
	case strings.HasPrefix(string(id), playerPrefix):
		return Players
	case strings.HasPrefix(string(id), shardPrefix):
		return Shards
	case id == HostIdentity:
		return Host
	default:
		return 0
	}
}

// Address names a shard a message can be posted to: "<project>.<shard>". It is the part of a
// shard's [Identity] after "s:", so a message from the shard at an address arrives with the sender
// [Address.Identity]. The core gives an address no other meaning and does not check it: how one is
// reached is the host's business, and so is what to do with one that cannot be.
type Address string

// ShardAddress returns the address of the given shard of the given project.
func ShardAddress(project, shard string) Address {
	return Address(project + "." + shard)
}

// Identity returns the identity inputs from the shard at this address carry.
func (a Address) Identity() Identity {
	return Identity(shardPrefix + string(a))
}

// Split returns the project and the shard the address names, and whether it is of the form
// "<project>.<shard>" with neither part empty.
func (a Address) Split() (string, string, bool) {
	project, shard, found := strings.Cut(string(a), ".")
	if !found || project == "" || shard == "" || strings.Contains(shard, ".") {
		return "", "", false
	}

	return project, shard, true
}

// Address returns the address of the shard id names and true when id is a shard identity, or ""
// and false. A system uses it to post an answer back to the shard a command came from.
func (id Identity) Address() (Address, bool) {
	addr, ok := cutPrefix(id, shardPrefix)
	return Address(addr), ok
}
