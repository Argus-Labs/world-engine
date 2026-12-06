// Package bridge holds what the project's two shards say to each other: the message types, the
// name of the module both declare them in, and the shards' addresses.
//
// A message travels under its wire name, "<module>.<TypeName>", so both shards declare it in a
// module of the same name: the sender as an outbox, the receiver as a command that accepts
// shards. Each shard's package has a Bridge function that does so. One shard cannot declare one
// type as both, so each direction has a type of its own.
//
// Keeping the types in one package that both shards import is what keeps the two sides in step.
// After a change here, run `world gen` for both shards: each pins the messages in its own
// cardinal.lock, and the two must number a message's fields alike.
package bridge

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// ModuleName is the name of the module each shard declares the messages in. It prefixes their
// wire names: "bridge.Moved".
const ModuleName = "bridge"

// The shards of the project, as world.toml names them.
const (
	GameShard = "game"
	ChatShard = "chat"
)

// Moved is what the game shard tells the chat shard when a player joins or moves.
type Moved struct {
	Player   cardinal.Identity
	Nickname string
	X        int32
	Y        int32
}

// Said is what the chat shard tells the game shard when a player says something.
type Said struct {
	Player cardinal.Identity
	Text   string
}

// Game returns the address of a project's game shard. A shard is told its project by the
// CARDINAL_PROJECT variable, which `world start` sets from world.toml.
func Game(project string) cardinal.Address {
	return cardinal.ShardAddress(project, GameShard)
}

// Chat returns the address of a project's chat shard.
func Chat(project string) cardinal.Address {
	return cardinal.ShardAddress(project, ChatShard)
}
