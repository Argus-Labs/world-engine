// Package game is the game shard: players join, move around and leave. Every move is reported
// to the chat shard, and what a player says there is shown over its avatar here.
//
// Everything the shard keeps and every message it takes or sends is registered in New. The wire
// schema of those types is pinned in world.lock, and wire.gen.go holds their codecs: run
// `world gen ./server/game/game` after changing a type, and commit what it writes.
package game

import (
	"log/slog"
	"time"

	"github.com/argus-labs/world-engine/templates/multi-shard/server/bridge"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/session"
)

const (
	// IdleAfter is how long a player may send nothing before it is set offline.
	IdleAfter = 5 * time.Minute
	// SpeechLasts is how long what a player said stays over its avatar.
	SpeechLasts = 10 * time.Second
)

// Config is what the shard is told when it starts.
type Config struct {
	// Project is the project the shard belongs to, which is the first half of every shard's
	// address.
	Project string
}

// chat returns the address of the project's chat shard.
func (c Config) chat() world.Address {
	return bridge.Chat(c.Project)
}

// Game holds the stores, messages, and framework subsystems of the game shard.
type Game struct {
	cfg Config

	Sessions session.Signals
	ISC      *intershard.State

	ToChat   world.Outbox[bridge.Moved]
	FromChat world.Command[bridge.Said]

	Players  world.Table[Player]
	Position world.Table[Position]
	Activity world.Table[Activity]
	Speech   world.Table[Speech]

	Join  world.Command[Join]
	Move  world.Command[Move]
	Leave world.Command[Leave]

	Joined world.Event[PlayerJoined]
	Moved  world.Event[PlayerMoved]
	Left   world.Event[PlayerLeft]
}

// New registers the game shard's stores, messages, and framework subsystems on reg.
//
//world:game
func New(reg *world.Registry, cfg Config) *Game {
	return &Game{
		cfg:      cfg,
		Sessions: session.NewSignals(reg),
		ISC:      intershard.NewState(reg),

		ToChat:   world.NewOutbox[bridge.Moved](reg, bridge.MovedName),
		FromChat: world.NewCommand[bridge.Said](reg, bridge.SaidName, world.From(world.Shards)),

		Players:  world.NewTable[Player](reg, "game.Player", world.Public),
		Position: world.NewTable[Position](reg, "game.Position", world.Public),
		Activity: world.NewTable[Activity](reg, "game.Activity", world.Public),
		Speech:   world.NewTable[Speech](reg, "game.Speech", world.Public),

		Join:  world.NewCommand[Join](reg, "game.Join"),
		Move:  world.NewCommand[Move](reg, "game.Move"),
		Leave: world.NewCommand[Leave](reg, "game.Leave"),

		Joined: world.NewEvent[PlayerJoined](reg, "game.PlayerJoined"),
		Moved:  world.NewEvent[PlayerMoved](reg, "game.PlayerMoved"),
		Left:   world.NewEvent[PlayerLeft](reg, "game.PlayerLeft"),
	}
}

// Update advances the game shard by one tick.
func (g *Game) Update(ctx *world.Context) {
	g.ISC.Process(ctx)
	g.handleJoins(ctx)
	g.handleMoves(ctx)
	g.handleLeaves(ctx)
	g.expireIdle(ctx)
	g.hearChat(ctx)
	g.fadeSpeech(ctx)
}

func (g *Game) handleJoins(ctx *world.Context) {
	for cmd := range g.Join.All(ctx) {
		if cmd.Body.Nickname == "" {
			cmd.Reject("a player needs a nickname")

			continue
		}

		if _, _, joined := g.Players.FirstOwnedBy(cmd.Sender); joined {
			cmd.Reject("you are in the game already")

			continue
		}

		e := ctx.Entities.Spawn(cmd.Sender)
		g.Players.Set(e, Player{Nickname: cmd.Body.Nickname})
		g.Position.Set(e, Position{X: cmd.Body.X, Y: cmd.Body.Y})
		g.Activity.Set(e, Activity{Online: true, LastActive: ctx.Tick})

		g.Joined.Broadcast(ctx, PlayerJoined{
			Player: cmd.Sender, Nickname: cmd.Body.Nickname, X: cmd.Body.X, Y: cmd.Body.Y,
		})

		// A posted message is kept until the chat shard has it: it leaves when this tick's
		// snapshot is durable, and again after a crash, until the broker has accepted it. The
		// outbox refuses a post when the chat shard has been away so long that its messages fill
		// the outbox, or when the message is larger than the broker takes. The player still joins:
		// the chat is told where the player stands with its next move.
		if err := g.ToChat.PostDurable(ctx, g.cfg.chat(), bridge.Moved{
			Player: cmd.Sender, Nickname: cmd.Body.Nickname, X: cmd.Body.X, Y: cmd.Body.Y,
		}); err != nil {
			ctx.Log.Warn("the chat shard is not told that a player joined",
				slog.String("player", string(cmd.Sender)), slog.String("error", err.Error()))
		}

		ctx.Log.Info("a player joined",
			slog.String("nickname", cmd.Body.Nickname), slog.String("player", string(cmd.Sender)))
	}
}

func (g *Game) handleMoves(ctx *world.Context) {
	for cmd := range g.Move.All(ctx) {
		e, player, joined := g.Players.FirstOwnedBy(cmd.Sender)
		if !joined {
			cmd.Reject("join the game first")

			continue
		}

		// A player who was set offline is back with its first move.
		if activity, _ := g.Activity.Get(e); !activity.Online {
			g.Joined.Broadcast(ctx, PlayerJoined{
				Player: cmd.Sender, Nickname: player.Nickname, X: cmd.Body.X, Y: cmd.Body.Y,
			})
		}

		g.Position.Set(e, Position{X: cmd.Body.X, Y: cmd.Body.Y})
		g.Activity.Set(e, Activity{Online: true, LastActive: ctx.Tick})

		g.Moved.Broadcast(ctx, PlayerMoved{Player: cmd.Sender, X: cmd.Body.X, Y: cmd.Body.Y})

		// A refused post does not stop the move: the next one tells the chat.
		if err := g.ToChat.PostDurable(ctx, g.cfg.chat(), bridge.Moved{
			Player: cmd.Sender, Nickname: player.Nickname, X: cmd.Body.X, Y: cmd.Body.Y,
		}); err != nil {
			ctx.Log.Warn("the chat shard is not told that a player moved",
				slog.String("player", string(cmd.Sender)), slog.String("error", err.Error()))
		}
	}
}

func (g *Game) handleLeaves(ctx *world.Context) {
	for cmd := range g.Leave.All(ctx) {
		e, _, joined := g.Players.FirstOwnedBy(cmd.Sender)
		if !joined {
			cmd.Reject("you are not in the game")

			continue
		}

		// Destroying the entity removes its rows with it.
		ctx.Entities.Destroy(e)
		g.Left.Broadcast(ctx, PlayerLeft{Player: cmd.Sender})
	}
}

func (g *Game) expireIdle(ctx *world.Context) {
	idle := ctx.Ticks(IdleAfter)

	for e, activity := range g.Activity.All() {
		if !activity.Online || ctx.Tick < activity.LastActive+idle {
			continue
		}

		g.Activity.Set(e, Activity{Online: false, LastActive: activity.LastActive})
		g.Left.Broadcast(ctx, PlayerLeft{Player: ctx.Entities.Owner(e)})
	}
}

func (g *Game) hearChat(ctx *world.Context) {
	for cmd := range g.FromChat.All(ctx) {
		// A player may chat without being in the game. That is no error: the reply to a message
		// from another shard goes nowhere, and one that is not ok is only logged by the link.
		if e, _, joined := g.Players.FirstOwnedBy(cmd.Body.Player); joined {
			g.Speech.Set(e, Speech{Text: cmd.Body.Text, Until: ctx.Plus(SpeechLasts)})
		}
	}
}

func (g *Game) fadeSpeech(ctx *world.Context) {
	for e, speech := range g.Speech.All() {
		if ctx.Tick >= speech.Until {
			g.Speech.Delete(e)
		}
	}
}
