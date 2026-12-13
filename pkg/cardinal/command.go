package cardinal

import (
	"slices"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/command"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/plugin"
)

// Idempotent makes a command retry-safe. Embed it in any command struct (sync.Target embeds it
// automatically). Cardinal judges each nonzero CommandID a player sends once and remembers the
// verdict for 30 s of server time, at most 256 IDs per player, oldest dropped first. A repeat
// never reaches a handler: a repeat of an admitted command is dropped, and a repeat of a rejected
// one is rejected again, so a client may send the same payload again until it hears back. 0 means
// no ID: every copy is judged. The memory is not persisted across shard restarts.
type Idempotent = command.Idempotent

// Senders declares who may send a command. Pass it to RegisterCommand. A command registered
// without one accepts both kinds of sender.
type Senders uint8

const (
	FromPlayers Senders = 1 << iota // Only clients, as authenticated players
	FromShards                      // Only other shards, through SendToShard
)

// Reason says why Cardinal rejected a command before any handler saw it.
type Reason string

const (
	PlayerOnly  Reason = "player_only"  // A shard sent a command registered FromPlayers
	ShardOnly   Reason = "shard_only"   // A player sent a command registered FromShards
	StaleTarget Reason = "stale_target" // The target is gone, another lifetime, or not visible to the sender
	NoAuthority Reason = "no_authority" // The sender can view the target but has no authority over it
)

// CommandRejected is the event Cardinal sends to a player whose command it rejected. Game-rule
// rejections, such as cooldowns, stay game events.
type CommandRejected struct {
	Command   string
	Reason    Reason
	CommandID uint64 // The rejected command's CommandID; 0 if it had none
}

func (CommandRejected) Name() string { return "command_rejected" }

// idempotentCommand is a command that embeds Idempotent (directly or via sync.Target).
type idempotentCommand interface {
	SyncCommandID() uint64
}

func commandIDOf(payload any) uint64 {
	if c, ok := payload.(idempotentCommand); ok {
		return c.SyncCommandID()
	}

	return 0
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
	at      time.Time // the timestamp of the tick that judged it
	verdict Reason
}

// commandMemory holds, per player, the judged command IDs oldest first. It lives on the tick and
// is not persisted. A player with nothing remembered has no entry.
type commandMemory map[string][]judgedCommand

// recall returns the verdict a player's command ID got, if it is remembered. ID 0 never is.
func (m commandMemory) recall(player string, id uint64) (Reason, bool) {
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
func (m commandMemory) remember(player string, c judgedCommand) {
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

// admitCommands enforces command sender policies, idempotency, and plugin Admit hooks before any
// system reads the tick's commands. It removes every command that is not admitted and tells each
// rejected player why.
func (w *World) admitCommands() {
	w.judged.forget(w.Timestamp())

	if len(w.commandSenders) == 0 && w.hooks == nil {
		return
	}

	type rejection struct {
		cmd    command.Command
		reason Reason
		id     uint64
	}

	var rejected []rejection

	w.commands.Retain(func(cmd command.Command) bool {
		keep, reason, id := w.admitCommand(cmd)
		if !keep && reason != "" {
			rejected = append(rejected, rejection{cmd: cmd, reason: reason, id: id})
		}

		return keep
	})

	for _, r := range rejected {
		if player, ok := r.cmd.Sender.Player(); ok {
			w.SendTo(player, CommandRejected{Command: r.cmd.Name, Reason: r.reason, CommandID: r.id})
			continue
		}

		w.tel.Logger.Warn().Str("command", r.cmd.Name).Str("sender", r.cmd.Sender.ID()).
			Str("reason", string(r.reason)).Msg("rejected a command from another shard")
	}
}

func (w *World) admitCommand(cmd command.Command) (bool, Reason, uint64) {
	id := commandIDOf(cmd.Payload)
	player, isPlayer := cmd.Sender.Player()

	if isPlayer && id != 0 {
		if reason, remembered := w.judged.recall(player, id); remembered {
			return false, reason, id
		}
	}

	verdict := w.judgeSender(cmd)
	if verdict.Outcome == plugin.Admitted {
		verdict = w.hooks.Admit(cmd)
	}

	switch verdict.Outcome {
	case plugin.Admitted:
		if isPlayer && id != 0 {
			w.rememberCommand(player, id, "")
		}

		return true, "", id
	case plugin.Rejected:
		reason := Reason(verdict.Reason)
		if isPlayer && id != 0 {
			w.rememberCommand(player, id, reason)
		}

		return false, reason, id
	case plugin.Dropped:
		return false, "", id
	}

	return true, "", id
}

func (w *World) judgeSender(cmd command.Command) plugin.Verdict {
	_, isPlayer := cmd.Sender.Player()
	switch w.commandSenders[cmd.Name] {
	case FromPlayers:
		if !isPlayer {
			return plugin.Verdict{Outcome: plugin.Rejected, Reason: string(PlayerOnly)}
		}
	case FromShards:
		if isPlayer {
			return plugin.Verdict{Outcome: plugin.Rejected, Reason: string(ShardOnly)}
		}
	}

	return plugin.Verdict{}
}

func (w *World) rememberCommand(player string, id uint64, verdict Reason) {
	if w.judged == nil {
		w.judged = commandMemory{}
	}

	w.judged.remember(player, judgedCommand{id: id, at: w.Timestamp(), verdict: verdict})
}
