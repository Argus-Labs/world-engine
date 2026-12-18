package session

import (
	"reflect"

	"github.com/argus-labs/world-engine/world"
)

// Connected is the host input a shard receives in the first tick after an identity that had no
// session opened one. An identity whose session is replaced by a newer one stays connected, and
// no input is sent.
type Connected struct {
	Identity world.Identity
}

// Disconnected is the host input a shard receives in the first tick after an identity's session
// ended with no newer session in its place.
type Disconnected struct {
	Identity world.Identity
}

// Signals holds the registered host inputs through which the host tells a game about player
// session lifecycle transitions.
type Signals struct {
	Connected    world.Input[Connected]
	Disconnected world.Input[Disconnected]
}

// NewSignals registers the host inputs [Connected] ("session.Connected") and [Disconnected]
// ("session.Disconnected"). A game that wants session notices calls NewSignals or [NewRoster]
// inside its factory; a game that leaves them out is told nothing, at no cost.
//
// After a server restart no prior session survives and no Disconnected is sent for the ones
// cut off; a game that tracks connected players in its state handles restarts in a
// [world.Registry.OnRestore] hook (as [NewRoster] does).
func NewSignals(reg *world.Registry) Signals {
	return Signals{
		Connected:    world.NewInput[Connected](reg, "session.Connected"),
		Disconnected: world.NewInput[Disconnected](reg, "session.Disconnected"),
	}
}

// HasSignals reports whether a shard's schema declares the session lifecycle host inputs
// ([Connected] and [Disconnected]).
func HasSignals(schema []world.SchemaEntry) bool {
	var connected, disconnected bool

	connType := reflect.TypeFor[Connected]()
	discType := reflect.TypeFor[Disconnected]()

	for i := range schema {
		entry := &schema[i]
		if entry.Kind != world.KindInput || entry.Senders&world.Host == 0 {
			continue
		}

		switch entry.Type {
		case connType:
			connected = true
		case discType:
			disconnected = true
		}
	}

	return connected && disconnected
}
