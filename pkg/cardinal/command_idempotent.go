package cardinal

import (
	"slices"
	"time"
)

// Idempotent makes a command retry-safe. Embed it in a command struct and have the client set a
// nonzero CommandID. Cardinal judges each nonzero CommandID a player sends once and remembers the
// verdict for 30 s of the tick's server time, at most 256 IDs per player, oldest dropped first. A
// repeat never reaches a handler: a repeat of an admitted command is dropped, and a repeat of a
// rejected one is rejected again, so a client may send the same payload again until it hears back.
// 0 means no ID: every copy is judged. Commands from other shards are not deduplicated.
//
// The memory is not saved in snapshots, so a retry that arrives after a shard restart is judged
// afresh and may run a second time.
type Idempotent struct {
	CommandID uint64
}

func (i Idempotent) idempotentID() uint64 { return i.CommandID }

// idempotentCommand is implemented by every command type that embeds Idempotent.
type idempotentCommand interface {
	idempotentID() uint64
}

// How long, in the tick's server time, and how many per player, judged command IDs are
// remembered. A client that retries a command for longer than this may have it applied twice.
const (
	commandMemoryAge       = 30 * time.Second
	commandMemoryPerPlayer = 256
)

// judgedCommand is the verdict on one command ID, "" if it was admitted.
type judgedCommand struct {
	id      uint64
	at      time.Time // The timestamp of the tick that judged it
	verdict Reason
}

// commandMemory holds, per player, the judged command IDs oldest first. It lives on the World and
// is not persisted. A player with nothing remembered has no entry.
type commandMemory map[PlayerID][]judgedCommand

// recall returns the verdict a player's command ID got, if it is remembered. ID 0 never is.
func (m commandMemory) recall(player PlayerID, id uint64) (Reason, bool) {
	if id == 0 {
		return "", false
	}

	for _, c := range m[player] {
		if c.id == id {
			return c.verdict, true
		}
	}

	return "", false
}

// remember records a verdict, dropping the player's oldest past commandMemoryPerPlayer.
func (m commandMemory) remember(player PlayerID, c judgedCommand) {
	if c.id == 0 {
		return
	}

	m[player] = append(m[player], c)
	if over := len(m[player]) - commandMemoryPerPlayer; over > 0 {
		m[player] = slices.Delete(m[player], 0, over)
	}
}

// forget drops every verdict commandMemoryAge old or older at now, and every player left empty.
func (m commandMemory) forget(now time.Time) {
	for player, judged := range m {
		young := slices.IndexFunc(judged, func(c judgedCommand) bool { return now.Sub(c.at) < commandMemoryAge })
		switch young {
		case -1:
			delete(m, player)
		case 0:
		default:
			m[player] = slices.Delete(judged, 0, young)
		}
	}
}
