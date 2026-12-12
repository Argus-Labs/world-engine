package game

import (
	"log/slog"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
)

const (
	// IdleAfter is how long a player may send nothing before it is set offline.
	IdleAfter = 5 * time.Minute
	// SpeechLasts is how long what a player said stays over its avatar.
	SpeechLasts = 10 * time.Second
)

// avatar returns the avatar the identity owns.
func avatar(world cardinal.Entities, players cardinal.Read[Player], id cardinal.Identity) (cardinal.Entity, bool) {
	for e := range world.OwnedBy(id) {
		if players.Has(e) {
			return e, true
		}
	}

	return 0, false
}

// JoinSystem gives the sender of every Join command an avatar, and tells the chat shard where it
// stands.
type JoinSystem struct {
	Commands cardinal.Cmds[Join]
	World    cardinal.Entities
	Players  cardinal.Write[Player]
	Position cardinal.Write[Position]
	Activity cardinal.Write[Activity]
	Joined   cardinal.Emit[PlayerJoined]
	ToChat   cardinal.Post[bridge.Moved]
	Log      cardinal.Log

	// Config is the shard's configuration. A field that is not a handle is set once, in the
	// manifest, and never changes.
	Config Config
}

// Run implements the system.
func (s JoinSystem) Run(t cardinal.Tick) {
	s.Commands.Each(func(cmd cardinal.Cmd[Join]) error {
		if cmd.Body.Nickname == "" {
			return cardinal.Reject("a player needs a nickname")
		}

		if _, joined := avatar(s.World, s.Players.Read, cmd.Sender); joined {
			return cardinal.Reject("you are in the game already")
		}

		e := s.World.Spawn(cmd.Sender)
		s.Players.Set(e, Player{Nickname: cmd.Body.Nickname})
		s.Position.Set(e, Position{X: cmd.Body.X, Y: cmd.Body.Y})
		s.Activity.Set(e, Activity{Online: true, LastActive: t.Number})

		s.Joined.Send(PlayerJoined{Player: cmd.Sender, Nickname: cmd.Body.Nickname, X: cmd.Body.X, Y: cmd.Body.Y})

		// A posted message is kept until the chat shard has it: it leaves when this tick is
		// durable, and again after a crash, until the broker has accepted it. The outbox refuses a
		// post when the chat shard has been away so long that its messages fill the outbox, or
		// when the message is larger than the broker takes. The player still joins: the chat is
		// told where the player stands with its next move.
		if err := s.ToChat.To(s.Config.chat(), bridge.Moved{
			Player: cmd.Sender, Nickname: cmd.Body.Nickname, X: cmd.Body.X, Y: cmd.Body.Y,
		}); err != nil {
			s.Log.Warn("the chat shard is not told that a player joined",
				slog.String("player", string(cmd.Sender)), slog.String("error", err.Error()))
		}

		s.Log.Info("a player joined",
			slog.String("nickname", cmd.Body.Nickname), slog.String("player", string(cmd.Sender)))

		return nil
	})
}

// MoveSystem moves the avatar of the sender of every Move command, and tells the chat shard.
type MoveSystem struct {
	Commands cardinal.Cmds[Move]
	World    cardinal.Entities
	Players  cardinal.Read[Player]
	Position cardinal.Write[Position]
	Activity cardinal.Write[Activity]
	Joined   cardinal.Emit[PlayerJoined]
	Moved    cardinal.Emit[PlayerMoved]
	ToChat   cardinal.Post[bridge.Moved]
	Log      cardinal.Log

	Config Config
}

// Run implements the system.
func (s MoveSystem) Run(t cardinal.Tick) {
	s.Commands.Each(func(cmd cardinal.Cmd[Move]) error {
		e, joined := avatar(s.World, s.Players, cmd.Sender)
		if !joined {
			return cardinal.Reject("join the game first")
		}

		player, _ := s.Players.Get(e)

		// A player who was set offline is back with its first move.
		if activity, _ := s.Activity.Get(e); !activity.Online {
			s.Joined.Send(PlayerJoined{Player: cmd.Sender, Nickname: player.Nickname, X: cmd.Body.X, Y: cmd.Body.Y})
		}

		s.Position.Set(e, Position{X: cmd.Body.X, Y: cmd.Body.Y})
		s.Activity.Set(e, Activity{Online: true, LastActive: t.Number})

		s.Moved.Send(PlayerMoved{Player: cmd.Sender, X: cmd.Body.X, Y: cmd.Body.Y})

		// A refused post (see JoinSystem) does not stop the move: the next one tells the chat.
		if err := s.ToChat.To(s.Config.chat(), bridge.Moved{
			Player: cmd.Sender, Nickname: player.Nickname, X: cmd.Body.X, Y: cmd.Body.Y,
		}); err != nil {
			s.Log.Warn("the chat shard is not told that a player moved",
				slog.String("player", string(cmd.Sender)), slog.String("error", err.Error()))
		}

		return nil
	})
}

// LeaveSystem removes the avatar of the sender of every Leave command.
type LeaveSystem struct {
	Commands cardinal.Cmds[Leave]
	World    cardinal.Entities
	Players  cardinal.Read[Player]
	Left     cardinal.Emit[PlayerLeft]
}

// Run implements the system.
func (s LeaveSystem) Run(cardinal.Tick) {
	s.Commands.Each(func(cmd cardinal.Cmd[Leave]) error {
		e, joined := avatar(s.World, s.Players, cmd.Sender)
		if !joined {
			return cardinal.Reject("you are not in the game")
		}

		// Destroying the entity removes its rows with it.
		s.World.Destroy(e)
		s.Left.Send(PlayerLeft{Player: cmd.Sender})

		return nil
	})
}

// IdleSystem sets a player offline when it has sent nothing for IdleAfter.
type IdleSystem struct {
	World    cardinal.Entities
	Activity cardinal.Write[Activity]
	Left     cardinal.Emit[PlayerLeft]
}

// Run implements the system.
func (s IdleSystem) Run(t cardinal.Tick) {
	// A tick has no wall clock. Time is counted in ticks, which a replay counts the same way.
	idle := t.Ticks(IdleAfter)

	for e, activity := range s.Activity.All() {
		if !activity.Online || t.Number < activity.LastActive+idle {
			continue
		}

		s.Activity.Set(e, Activity{Online: false, LastActive: activity.LastActive})
		s.Left.Send(PlayerLeft{Player: s.World.Owner(e)})
	}
}

// HearChatSystem takes what the chat shard reports: a player said something, and its avatar
// shows it for a while.
type HearChatSystem struct {
	// Said is declared in the bridge module as a command that accepts shards. Its sender is the
	// chat shard's identity, not a player's.
	Commands cardinal.Cmds[bridge.Said]
	World    cardinal.Entities
	Players  cardinal.Read[Player]
	Speech   cardinal.Write[Speech]
}

// Run implements the system.
func (s HearChatSystem) Run(t cardinal.Tick) {
	s.Commands.Each(func(cmd cardinal.Cmd[bridge.Said]) error {
		// A player may chat without being in the game. That is no error: the reply to a message
		// from another shard goes nowhere, and one that is not ok is only logged by the link.
		if e, joined := avatar(s.World, s.Players, cmd.Body.Player); joined {
			s.Speech.Set(e, Speech{Text: cmd.Body.Text, Until: t.Plus(SpeechLasts)})
		}

		return nil
	})
}

// FadeSpeechSystem removes what a player said once it has been shown long enough.
type FadeSpeechSystem struct {
	Speech cardinal.Write[Speech]
}

// Run implements the system.
func (s FadeSpeechSystem) Run(t cardinal.Tick) {
	for e, speech := range s.Speech.All() {
		if t.Number >= speech.Until {
			s.Speech.Delete(e)
		}
	}
}
