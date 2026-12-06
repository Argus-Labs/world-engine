// Package linked is a small game whose manifest includes two of the framework's own modules
// beside its own: transport's, for the session signals, and isc's, for the record of what the
// shard has taken from other shards. `world gen ./cli/commands/gen/testdata/linked` wrote its
// cardinal.lock, which covers the types of all three; the tests of package gen boot the game on
// that lock and check that the lock is current.
package linked

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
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
	World   cardinal.Entities
	Beacons cardinal.Write[Beacon]
}

// Run implements the system.
func (s seed) Run(cardinal.Tick) {
	s.Beacons.Set(s.World.Spawn(cardinal.HostIdentity), Beacon{})
}

// countVisits keeps Visits from the session signals of transport.Module.
type countVisits struct {
	Connected cardinal.Recv[transport.Connected]
	Visits    cardinal.WriteSingleton[Visits]
}

// Run implements the system.
func (s countVisits) Run(cardinal.Tick) {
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
	Commands cardinal.Cmds[Light]
	Beacons  cardinal.Write[Beacon]
}

// Run implements the system.
func (s switchBeacons) Run(cardinal.Tick) {
	s.Commands.Each(func(cmd cardinal.Cmd[Light]) error {
		for e, beacon := range s.Beacons.All() {
			s.Beacons.Set(e, Beacon{Lit: cmd.Body.On, Switched: beacon.Switched + 1})
		}

		return nil
	})
}

// Module returns the game's own module.
func Module() cardinal.ModuleDef {
	return cardinal.Module(ModuleName,
		cardinal.Component[Beacon](cardinal.Public),
		cardinal.Singleton[Visits](cardinal.Public),
		cardinal.Command[Light](),
		cardinal.Init[seed](),
		cardinal.System[countVisits](),
		cardinal.System[switchBeacons](),
	)
}

// Modules returns the shard's manifest: the framework's two modules and the game's own.
func Modules() []cardinal.ModuleDef {
	return []cardinal.ModuleDef{
		transport.Module(),
		isc.Module(),
		Module(),
	}
}
