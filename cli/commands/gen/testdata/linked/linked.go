// Package linked is a small game whose manifest includes two of the framework's own modules
// beside its own: session, for connection signals, and intershard, for the record of what the
// shard has taken from other shards. `world gen ./cli/commands/gen/testdata/linked` wrote its
// world.lock, which covers the types of all three; the tests of package gen boot the game on
// that lock and check that the lock is current.
package linked

import (
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/intershard"
	"github.com/argus-labs/world-engine/pkg/world/session"
)

// ModuleName is the name of the game's own module.
const ModuleName = "linked"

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

// seed builds the state a run starts from: one beacon.
type seed struct {
	World   world.Entities
	Beacons world.Write[Beacon]
}

// Run implements the system.
func (s seed) Run(world.Tick) {
	s.Beacons.Set(s.World.Spawn(world.HostIdentity), Beacon{})
}

// countVisits keeps Visits from the session signals of session.Module.
type countVisits struct {
	Connected world.Recv[session.Connected]
	Visits    world.WriteSingleton[Visits]
}

// Run implements the system.
func (s countVisits) Run(world.Tick) {
	if s.Connected.Len() == 0 {
		return
	}

	visits := s.Visits.Mut()

	for range s.Connected.All() {
		visits.Sessions++
	}
}

// switchBeacons applies every Light command.
type switchBeacons struct {
	Commands world.Cmds[Light]
	Beacons  world.Write[Beacon]
}

// Run implements the system.
func (s switchBeacons) Run(world.Tick) {
	s.Commands.Each(func(cmd world.Cmd[Light]) error {
		for e, beacon := range s.Beacons.All() {
			s.Beacons.Set(e, Beacon{Lit: cmd.Body.On, Switched: beacon.Switched + 1})
		}

		return nil
	})
}

// Module returns the game's own module.
func Module() world.ModuleDef {
	return world.Module(ModuleName,
		world.Component[Beacon](world.Public),
		world.Singleton[Visits](world.Public),
		world.Command[Light](),
		world.Init(seed{}),
		world.System(countVisits{}),
		world.System(switchBeacons{}),
	)
}

// Modules returns the shard's manifest: the framework's two modules and the game's own.
//
//world:game
func Modules() []world.ModuleDef {
	return []world.ModuleDef{
		session.Module(),
		intershard.Module(),
		Module(),
	}
}
