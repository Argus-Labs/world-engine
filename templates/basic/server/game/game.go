// Package game is the example game: players with health who attack each other, and a graveyard
// for the ones who lose.
//
// Everything the world keeps and every message it takes or sends is registered in New. The wire
// schema of those types is pinned in world.lock, and wire.gen.go holds their codecs: run
// `world gen` after changing a type, and commit what it writes.
package game

import (
	"fmt"
	"log/slog"
	"strconv"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

const (
	// MaxHP is the health a player starts with, and the most regeneration gives back.
	MaxHP = 100
	// DefaultPlayers is how many players a run starts with.
	DefaultPlayers = 10
)

// DefaultPlayerName returns the nickname of the i-th player a run starts with.
func DefaultPlayerName(i int) string {
	return "default-" + strconv.Itoa(i)
}

// Game holds the stores, commands, events, and session signals of the shard.
type Game struct {
	Sessions session.Signals

	Tags     world.Table[PlayerTag]
	Health   world.Table[Health]
	Graves   world.Table[Gravestone]
	Presence world.Var[Presence]

	Create  world.Command[CreatePlayer]
	Attack  world.Command[AttackPlayer]
	Created world.Event[NewPlayer]
	Deaths  world.Event[PlayerDeath]
}

// New registers the game's stores, messages, and session signals on reg.
//
//world:game
func New(reg *world.Registry) *Game {
	return &Game{
		Sessions: session.NewSignals(reg),

		Tags:     world.NewTable[PlayerTag](reg, "game.PlayerTag", world.Public),
		Health:   world.NewTable[Health](reg, "game.Health", world.Public),
		Graves:   world.NewTable[Gravestone](reg, "game.Gravestone", world.Public),
		Presence: world.NewVar[Presence](reg, "game.Presence", world.Public),

		Create:  world.NewCommand[CreatePlayer](reg, "game.CreatePlayer"),
		Attack:  world.NewCommand[AttackPlayer](reg, "game.AttackPlayer"),
		Created: world.NewEvent[NewPlayer](reg, "game.NewPlayer"),
		Deaths:  world.NewEvent[PlayerDeath](reg, "game.PlayerDeath"),
	}
}

// Init builds the state a run starts from: DefaultPlayers players owned by the host.
func (g *Game) Init(ctx *world.Context) {
	for i := range DefaultPlayers {
		e := ctx.Entities.Spawn(world.HostIdentity)
		g.Tags.Set(e, PlayerTag{Nickname: DefaultPlayerName(i)})
		g.Health.Set(e, Health{HP: MaxHP})
	}
}

// OnRestore clears online session presence because no client session survives a host restart.
func (g *Game) OnRestore(*world.Context) {
	g.Presence.Set(Presence{})
}

// Update advances the game by one tick.
func (g *Game) Update(ctx *world.Context) {
	g.trackSessions(ctx)
	g.createPlayers(ctx)
	g.regen()
	g.attackPlayers(ctx)
}

func (g *Game) trackSessions(ctx *world.Context) {
	var connected, disconnected uint32
	for range g.Sessions.Connected.All(ctx) {
		connected++
	}

	for range g.Sessions.Disconnected.All(ctx) {
		disconnected++
	}

	if connected == 0 && disconnected == 0 {
		return
	}

	presence := g.Presence.Mut()
	presence.Online += connected

	if disconnected >= presence.Online {
		presence.Online = 0
	} else {
		presence.Online -= disconnected
	}
}

func (g *Game) createPlayers(ctx *world.Context) {
	for cmd := range g.Create.All(ctx) {
		nickname := cmd.Body.Nickname
		if nickname == "" {
			cmd.Reject("a player needs a nickname")

			continue
		}

		if _, exists := g.findPlayer(nickname); exists {
			cmd.Reject(fmt.Sprintf("the nickname %q is taken", nickname))

			continue
		}

		e := ctx.Entities.Spawn(cmd.Sender)
		g.Tags.Set(e, PlayerTag{Nickname: nickname})
		g.Health.Set(e, Health{HP: MaxHP})
		g.Created.Broadcast(ctx, NewPlayer{Nickname: nickname})

		ctx.Log.Info("created a player",
			slog.String("nickname", nickname),
			slog.String("sender", string(cmd.Sender)))
	}
}

func (g *Game) regen() {
	for e, health := range g.Health.All() {
		if health.HP < MaxHP {
			g.Health.Set(e, Health{HP: health.HP + 1})
		}
	}
}

func (g *Game) attackPlayers(ctx *world.Context) {
	for cmd := range g.Attack.All(ctx) {
		target, found := g.findPlayer(cmd.Body.Target)
		if !found {
			cmd.Reject(fmt.Sprintf("no player is called %q", cmd.Body.Target))

			continue
		}

		health, ok := g.Health.Get(target)
		if !ok {
			cmd.Reject(fmt.Sprintf("%q cannot be damaged", cmd.Body.Target))

			continue
		}

		health.HP -= int(cmd.Body.Damage)
		if health.HP > 0 {
			g.Health.Set(target, health)

			continue
		}

		// Destroying the entity removes its rows with it.
		ctx.Entities.Destroy(target)
		g.Deaths.To(ctx, cmd.Sender, PlayerDeath{Nickname: cmd.Body.Target, Killer: cmd.Sender})

		grave := ctx.Entities.Spawn(world.HostIdentity)
		g.Graves.Set(grave, Gravestone{Nickname: cmd.Body.Target, DiedAt: ctx.Tick})

		ctx.Log.Info("a player died",
			slog.String("nickname", cmd.Body.Target),
			slog.String("killer", string(cmd.Sender)))
	}
}

func (g *Game) findPlayer(nickname string) (world.Entity, bool) {
	for e, tag := range g.Tags.All() {
		if tag.Nickname == nickname {
			return e, true
		}
	}

	return 0, false
}
