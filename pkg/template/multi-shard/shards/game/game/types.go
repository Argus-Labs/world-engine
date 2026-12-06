package game

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// -------------------------------------------------------------------------------------------------
// State
// -------------------------------------------------------------------------------------------------

// Player marks an entity as a player's avatar and names it. The avatar is owned by the player.
type Player struct {
	Nickname string
}

// Position is where an avatar stands.
type Position struct {
	X int32
	Y int32
}

// Activity says whether a player is taking part, and the tick of its last command. A player who
// sends nothing for IdleAfter is set offline, and comes back with its next move.
type Activity struct {
	Online     bool
	LastActive cardinal.TickNum
}

// Speech is the last thing a player said in the chat shard, and the tick it fades at.
type Speech struct {
	Text  string
	Until cardinal.TickNum
}

// -------------------------------------------------------------------------------------------------
// Messages
// -------------------------------------------------------------------------------------------------

// Join is the command that gives its sender an avatar.
type Join struct {
	Nickname string
	X        int32
	Y        int32
}

// Move is the command that moves its sender's avatar.
type Move struct {
	X int32
	Y int32
}

// Leave is the command that removes its sender's avatar.
type Leave struct{}

// PlayerJoined is the event every client receives when a player joins or comes back online.
type PlayerJoined struct {
	Player   cardinal.Identity
	Nickname string
	X        int32
	Y        int32
}

// PlayerMoved is the event every client receives when a player moves.
type PlayerMoved struct {
	Player cardinal.Identity
	X      int32
	Y      int32
}

// PlayerLeft is the event every client receives when a player leaves or goes offline.
type PlayerLeft struct {
	Player cardinal.Identity
}
