package game

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// -------------------------------------------------------------------------------------------------
// State
// -------------------------------------------------------------------------------------------------

// PlayerTag marks an entity as a player and names it.
type PlayerTag struct {
	Nickname string
}

// Health is how many hit points an entity has left.
type Health struct {
	HP int
}

// Gravestone is what is left of a player who died, and the tick the player died in.
type Gravestone struct {
	Nickname string
	DiedAt   cardinal.TickNum
}

// Presence counts the identities that have a session open on the shard.
type Presence struct {
	Online uint32
}

// -------------------------------------------------------------------------------------------------
// Messages
// -------------------------------------------------------------------------------------------------

// CreatePlayer is the command that creates a player owned by its sender.
type CreatePlayer struct {
	Nickname string
}

// AttackPlayer is the command that damages the player with the given nickname.
type AttackPlayer struct {
	Target string
	Damage uint32
}

// NewPlayer is the event every client receives when a player is created.
type NewPlayer struct {
	Nickname string
}

// PlayerDeath is the event the killer receives when its attack kills a player.
type PlayerDeath struct {
	Nickname string
	Killer   cardinal.Identity
}

// PlayerDied is the signal the attack system sends the graveyard system, inside one tick.
type PlayerDied struct {
	Nickname string
}
