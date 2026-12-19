// Package linked is a small game that includes two of the framework's own subsystems beside its
// own: session.Signals, for connection signals, and intershard.State, for the record of what the
// shard has taken from other shards. `world gen ./cli/commands/gen/testdata/linked` wrote its
// world.lock, which covers the types of all three; the tests of package gen boot the game on
// that lock and check that the lock is current.
package linked

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/session"
)

// Beacon is a light a player switches.
type Beacon struct {
	Lit bool
	// Switched counts the Light commands the beacon has taken.
	Switched uint32
}

// Visits counts the sessions that have connected to the shard.
type Visits struct {
	Sessions uint32
}

// Light switches every beacon on or off.
type Light struct {
	On bool
}

// Game holds the stores, commands, and framework subsystems of the linked game.
type Game struct {
	Sessions session.Signals
	ISC      *intershard.State
	Beacons  world.Table[Beacon]
	Visits   world.Var[Visits]
	Light    world.Command[Light]
}

// New registers the game's stores, commands, and framework subsystems on reg.
//
//world:game
func New(reg *world.Registry) *Game {
	return &Game{
		Sessions: session.NewSignals(reg),
		ISC:      intershard.NewState(reg),
		Beacons:  world.NewTable[Beacon](reg, "linked.Beacon", world.Public),
		Visits:   world.NewVar[Visits](reg, "linked.Visits", world.Public),
		Light:    world.NewCommand[Light](reg, "linked.Light"),
	}
}

// Init builds the state a run starts from: one beacon.
func (g *Game) Init(ctx *world.Context) {
	g.Beacons.Set(ctx.Entities.Spawn(world.HostIdentity), Beacon{})
}

// Update processes inter-shard bookkeeping, session connection signals, and Light commands.
func (g *Game) Update(ctx *world.Context) {
	g.ISC.Process(ctx)

	for range g.Sessions.Connected.All(ctx) {
		g.Visits.Mut().Sessions++
	}

	for cmd := range g.Light.All(ctx) {
		for e, beacon := range g.Beacons.All() {
			g.Beacons.Set(e, Beacon{Lit: cmd.Body.On, Switched: beacon.Switched + 1})
		}
	}
}
