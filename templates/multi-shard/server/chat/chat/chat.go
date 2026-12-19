// Package chat is the chat shard: players say things, and the shard keeps the last lines. It
// hears from the game shard where each player is, and tells the game shard what each says.
//
// Everything the shard keeps and every message it takes or sends is registered in New. The wire
// schema of those types is pinned in world.lock, and wire.gen.go holds their codecs: run
// `world gen ./server/chat/chat` after changing a type, and commit what it writes.
package chat

import (
	"fmt"
	"log/slog"

	"github.com/argus-labs/world-engine/templates/multi-shard/server/bridge"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/session"
)

const (
	// Announcer is the author of the lines the shard writes itself.
	Announcer = "game"
	// MaxLines is how many lines the log keeps.
	MaxLines = 100
	// MaxText is the longest text a player may say, in bytes.
	MaxText = 280
)

// Config is what the shard is told when it starts.
type Config struct {
	// Project is the project the shard belongs to, which is the first half of every shard's
	// address.
	Project string
}

// game returns the address of the project's game shard.
func (c Config) game() world.Address {
	return bridge.Game(c.Project)
}

// Game holds the stores, messages, and framework subsystems of the chat shard.
type Game struct {
	cfg Config

	Sessions session.Signals
	ISC      *intershard.State

	ToGame   world.Outbox[bridge.Said]
	FromGame world.Command[bridge.Moved]

	Members world.Table[Member]
	Lines   world.Table[Line]
	Log     world.Var[Log]

	Say   world.Command[Say]
	Spoke world.Event[Spoke]
}

// New registers the chat shard's stores, messages, and framework subsystems on reg.
//
//world:game
func New(reg *world.Registry, cfg Config) *Game {
	return &Game{
		cfg:      cfg,
		Sessions: session.NewSignals(reg),
		ISC:      intershard.NewState(reg),

		ToGame:   world.NewOutbox[bridge.Said](reg, bridge.SaidName),
		FromGame: world.NewCommand[bridge.Moved](reg, bridge.MovedName, world.From(world.Shards)),

		Members: world.NewTable[Member](reg, "chat.Member", world.Public),
		Lines:   world.NewTable[Line](reg, "chat.Line", world.Public),
		Log:     world.NewVar[Log](reg, "chat.Log"),

		Say:   world.NewCommand[Say](reg, "chat.Say"),
		Spoke: world.NewEvent[Spoke](reg, "chat.Spoke"),
	}
}

// Update advances the chat shard by one tick.
func (g *Game) Update(ctx *world.Context) {
	g.ISC.Process(ctx)
	g.hearGame(ctx)
	g.handleSay(ctx)
	g.trimLog(ctx)
}

func (g *Game) writeLine(ctx *world.Context, owner world.Identity, author, text string) {
	count := g.Log.Mut()
	count.Written++

	e := ctx.Entities.Spawn(owner)
	g.Lines.Set(e, Line{Seq: count.Written, Author: author, Text: text, At: ctx.Tick})
	g.Spoke.Broadcast(ctx, Spoke{Author: author, Text: text})
}

func (g *Game) hearGame(ctx *world.Context) {
	for cmd := range g.FromGame.All(ctx) {
		moved := cmd.Body

		e, _, known := g.Members.FirstOwnedBy(moved.Player)
		if !known {
			e = ctx.Entities.Spawn(moved.Player)
		}

		g.Members.Set(e, Member{Nickname: moved.Nickname, X: moved.X, Y: moved.Y})

		g.writeLine(ctx, world.HostIdentity, Announcer,
			fmt.Sprintf("%s is at (%d, %d)", moved.Nickname, moved.X, moved.Y))
	}
}

func (g *Game) handleSay(ctx *world.Context) {
	for cmd := range g.Say.All(ctx) {
		text := cmd.Body.Text

		switch {
		case text == "":
			cmd.Reject("say something")

			continue
		case len(text) > MaxText:
			cmd.Reject(fmt.Sprintf("a line holds at most %d bytes", MaxText))

			continue
		}

		// A player the game shard has not reported yet speaks under its identity.
		author := string(cmd.Sender)
		if _, m, known := g.Members.FirstOwnedBy(cmd.Sender); known {
			author = m.Nickname
		}

		g.writeLine(ctx, cmd.Sender, author, text)

		// A posted message is kept until the game shard has it: it leaves when this tick's
		// snapshot is durable, and again after a crash, until the broker has accepted it. The
		// outbox refuses a post when the game shard has been away so long that its messages fill
		// the outbox, or when the message is larger than the broker takes. The line stays in the
		// chat's log; the game does not show it.
		if err := g.ToGame.PostDurable(ctx, g.cfg.game(), bridge.Said{Player: cmd.Sender, Text: text}); err != nil {
			ctx.Log.Warn("the game shard is not told what a player said",
				slog.String("player", string(cmd.Sender)), slog.String("error", err.Error()))
		}
	}
}

func (g *Game) trimLog(ctx *world.Context) {
	written := g.Log.Get().Written
	if written <= MaxLines {
		return
	}

	for e, line := range g.Lines.All() {
		if line.Seq <= written-MaxLines {
			ctx.Entities.Destroy(e)
		}
	}
}
