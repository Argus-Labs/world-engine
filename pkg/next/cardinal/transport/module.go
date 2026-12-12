package transport

import (
	"reflect"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// ModuleName is the name of the module [Module] returns. It prefixes the wire names of the
// session signals: "session.Connected" and so on.
const ModuleName = "session"

// Connected is the signal a shard receives, from the host, in the first tick after an identity
// that had no session opened one. An identity whose session is replaced by a newer one stays
// connected, and no signal is sent.
type Connected struct {
	Identity cardinal.Identity
}

// Disconnected is the signal a shard receives, from the host, in the first tick after an
// identity's session ended with no newer session in its place.
type Disconnected struct {
	Identity cardinal.Identity
}

// Started is the signal a shard receives, from the host, in the first tick after every start of
// the host process. No session survives a restart and no Disconnected is sent for the ones the
// stop cut off, so a game that keeps who is connected in its state clears it on this signal.
type Started struct {
	// StreamEpoch is the stream epoch the host serves its sessions under from now on.
	StreamEpoch uint64
}

// Module declares the signals with which the host tells a game about its sessions. A game that
// wants them adds the module to its manifest and receives them with cardinal.Recv; a game that
// leaves it out is told nothing, at no cost.
//
// The signals are inputs like any command: they are logged with the tick they arrive in and a
// replay delivers them again. They arrive in the order things happened, among the commands of the
// same tick, so a Connected precedes the first command of its identity's session.
//
// The three types are part of the game's wire schema: they need entries in its cardinal.lock,
// which `world gen` writes when this package is among the ones it is run on.
func Module() cardinal.ModuleDef {
	return cardinal.Module(ModuleName,
		cardinal.Signal[Connected](cardinal.External),
		cardinal.Signal[Disconnected](cardinal.External),
		cardinal.Signal[Started](cardinal.External),
	)
}

// HasModule reports whether a shard's schema declares the session signals, as host-injected
// signals: whether its manifest includes [Module].
func HasModule(schema []cardinal.SchemaEntry) bool {
	want := map[reflect.Type]bool{
		reflect.TypeFor[Connected]():    false,
		reflect.TypeFor[Disconnected](): false,
		reflect.TypeFor[Started]():      false,
	}

	for i := range schema {
		entry := &schema[i]
		if _, ok := want[entry.Type]; ok && entry.Kind == cardinal.KindSignal && entry.External {
			want[entry.Type] = true
		}
	}

	for _, found := range want {
		if !found {
			return false
		}
	}

	return true
}
