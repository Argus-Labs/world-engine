// Package testgame is a small World v3 game used by CLI tests to run real in-process shards
// without depending on the repository templates.
package testgame

import (
	"fmt"
	"strings"

	"github.com/argus-labs/world-engine/world"
)

const (
	// DefaultPlayers is the number of players Init spawns on a fresh run.
	DefaultPlayers = 5
	// MaxHP is the starting health of every spawned player.
	MaxHP = 100
)

// DefaultPlayerName returns the nickname of the i-th player spawned by Init.
func DefaultPlayerName(i int) string {
	return fmt.Sprintf("default-%d", i+1)
}

// PlayerTag names a player entity.
type PlayerTag struct {
	Nickname string
}

// Health is a player's remaining hit points.
type Health struct {
	HP int32
}

// Gravestone records a player that was defeated.
type Gravestone struct {
	Nickname string
	DiedAt   uint64
}

// CreatePlayer spawns a new player entity with the given nickname.
type CreatePlayer struct {
	Nickname string
}

// AttackPlayer deals damage to the named player.
type AttackPlayer struct {
	Target string
	Damage int32
}

// PlayerDeath is emitted when a player's health reaches zero.
type PlayerDeath struct {
	Nickname string
}

// Game holds the tables, commands, and events of the test game.
type Game struct {
	PlayerTag    world.Table[PlayerTag]
	Health       world.Table[Health]
	Gravestone   world.Table[Gravestone]
	CreatePlayer world.Command[CreatePlayer]
	AttackPlayer world.Command[AttackPlayer]
	PlayerDeath  world.Event[PlayerDeath]
}

// New registers the test game's stores and messages on reg.
func New(reg *world.Registry) *Game {
	return &Game{
		PlayerTag:    world.NewTable[PlayerTag](reg, "game.PlayerTag", world.Public),
		Health:       world.NewTable[Health](reg, "game.Health", world.Public),
		Gravestone:   world.NewTable[Gravestone](reg, "game.Gravestone", world.Public),
		CreatePlayer: world.NewCommand[CreatePlayer](reg, "game.CreatePlayer"),
		AttackPlayer: world.NewCommand[AttackPlayer](reg, "game.AttackPlayer"),
		PlayerDeath:  world.NewEvent[PlayerDeath](reg, "game.PlayerDeath"),
	}
}

// Init spawns the default players on a fresh run.
func (g *Game) Init(ctx *world.Context) {
	for i := range DefaultPlayers {
		e := ctx.Entities.Spawn("")
		g.PlayerTag.Set(e, PlayerTag{Nickname: DefaultPlayerName(i)})
		g.Health.Set(e, Health{HP: MaxHP})
	}
}

// Update processes player creation and attack commands.
func (g *Game) Update(ctx *world.Context) {
	g.handleCreates(ctx)
	g.handleAttacks(ctx)
}

func (g *Game) handleCreates(ctx *world.Context) {
	for cmd := range g.CreatePlayer.All(ctx) {
		nick := strings.TrimSpace(cmd.Body.Nickname)
		if nick == "" {
			cmd.Reject("nickname cannot be empty")
			continue
		}

		if _, exists := g.findPlayer(nick); exists {
			cmd.Reject(fmt.Sprintf("the nickname %q is taken", nick))
			continue
		}

		e := ctx.Entities.Spawn(cmd.Sender)
		g.PlayerTag.Set(e, PlayerTag{Nickname: nick})
		g.Health.Set(e, Health{HP: MaxHP})
	}
}

func (g *Game) handleAttacks(ctx *world.Context) {
	for cmd := range g.AttackPlayer.All(ctx) {
		if cmd.Body.Damage <= 0 {
			cmd.Reject("damage must be positive")
			continue
		}

		target, ok := g.findPlayer(cmd.Body.Target)
		if !ok {
			cmd.Reject(fmt.Sprintf("no player named %q", cmd.Body.Target))
			continue
		}

		hp, ok := g.Health.Get(target)
		if !ok {
			cmd.Reject(fmt.Sprintf("player %q has no health", cmd.Body.Target))
			continue
		}

		hp.HP -= cmd.Body.Damage
		if hp.HP > 0 {
			g.Health.Set(target, hp)
			continue
		}

		ctx.Entities.Destroy(target)

		grave := ctx.Entities.Spawn("")
		g.Gravestone.Set(grave, Gravestone{Nickname: cmd.Body.Target, DiedAt: uint64(ctx.Tick)})
		g.PlayerDeath.Broadcast(ctx, PlayerDeath{Nickname: cmd.Body.Target})
	}
}

func (g *Game) findPlayer(nickname string) (world.Entity, bool) {
	for e, tag := range g.PlayerTag.All() {
		if tag.Nickname == nickname {
			return e, true
		}
	}

	return 0, false
}
