package chat

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// -------------------------------------------------------------------------------------------------
// State
// -------------------------------------------------------------------------------------------------

// Member is what the chat knows of a player: the name the game shard gave it, and where the game
// shard last saw it. The entity is owned by the player.
type Member struct {
	Nickname string
	X        int32
	Y        int32
}

// Line is one line of the chat log.
type Line struct {
	// Seq numbers the lines from 1, in the order they were written.
	Seq uint64
	// Author is the nickname of the player who said it, or Announcer for a line the shard wrote.
	Author string
	Text   string
	// At is the tick the line was written in.
	At cardinal.TickNum
}

// Log counts the lines the shard has written. The newest MaxLines of them are kept.
type Log struct {
	Written uint64
}

// -------------------------------------------------------------------------------------------------
// Messages
// -------------------------------------------------------------------------------------------------

// Say is the command with which a player says something.
type Say struct {
	Text string
}

// Spoke is the event every client receives when a line is written.
type Spoke struct {
	Author string
	Text   string
}
