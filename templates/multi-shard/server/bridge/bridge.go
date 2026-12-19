// Package bridge holds what the project's two shards say to each other: the message types, their
// wire names, and the shards' addresses.
//
// A message travels under its wire name ("bridge.Moved", "bridge.Said"), so both shards register
// it under the same name: the sender with world.NewOutbox, the receiver with world.NewCommand
// accepting world.Shards. One shard cannot register one type as both, so each direction has a
// type of its own.
//
// Keeping the types in one package that both shards import is what keeps the two sides in step.
// After a change here, run `world gen` for both shards: each pins the messages in its own
// world.lock, and the two must number a message's fields alike.
package bridge

import (
	"github.com/argus-labs/world-engine/world"
)

// Namespace prefixes the wire names of every inter-shard message in this package.
const Namespace = "bridge"

// Wire names of the inter-shard messages exchanged by the two shards.
const (
	MovedName = Namespace + ".Moved"
	SaidName  = Namespace + ".Said"
)

// The shards of the project, as world.toml names them.
const (
	GameShard = "game"
	ChatShard = "chat"
)

// Moved is what the game shard tells the chat shard when a player joins or moves.
type Moved struct {
	Player   world.Identity
	Nickname string
	X        int32
	Y        int32
}

// Said is what the chat shard tells the game shard when a player says something.
type Said struct {
	Player world.Identity
	Text   string
}

// Game returns the address of a project's game shard. A shard is told its project by the
// WORLD_PROJECT variable, which `world start` sets from world.toml.
func Game(project string) world.Address {
	return world.ShardAddress(project, GameShard)
}

// Chat returns the address of a project's chat shard.
func Chat(project string) world.Address {
	return world.ShardAddress(project, ChatShard)
}
