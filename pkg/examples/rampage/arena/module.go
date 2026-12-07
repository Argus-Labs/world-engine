package arena

import (
	"github.com/argus-labs/world-engine/pkg/cardinal"
)

// Names of the arena's two modules. The first prefixes the wire names of the arena's types.
const (
	ModuleName      = "arena"
	AfterModuleName = "arena_after"
)

// Module declares the arena's state and messages, and the systems that run before combat: what
// they raise, combat resolves in the same tick. field is what answers combat's physics queries,
// and must be the one given to combat's Config.
//
// The arena declares its own two modules and names no other package's: the shard's game package
// puts them together with combat and the session signals (game.Modules). `world gen` on this
// package therefore pins the arena's types and nothing else.
func Module(cfg Config, field *Field) cardinal.ModuleDef {
	parts := make([]cardinal.Part, 0, 32)
	parts = append(parts, stateParts()...)
	parts = append(parts, messageParts()...)
	parts = append(parts, systemParts(cfg, field)...)

	return cardinal.Module(ModuleName, parts...)
}

// AfterModule lists the arena's systems that run after combat: they read what combat decided.
func AfterModule(cfg Config) cardinal.ModuleDef {
	return cardinal.Module(AfterModuleName,
		cardinal.System(Tally{RunTicks: cfg.RunTicks}),
		cardinal.System[Medic](),
	)
}

func stateParts() []cardinal.Part {
	return []cardinal.Part{
		cardinal.Component[Hero](cardinal.Owner),
		cardinal.Component[Intent](cardinal.Private),
		// Sent at most every HeadingEvery ticks. A hero's is marked urgent when it turns.
		cardinal.Component[Heading](cardinal.Public, cardinal.SyncEvery(HeadingEvery)),
		cardinal.Component[Mob](cardinal.Private),

		cardinal.Singleton[Wave](cardinal.Public),
		cardinal.Singleton[Director](cardinal.Private),
		// Who is connected outlives a run: the next run's heroes are seated from it.
		cardinal.Singleton[Roster](cardinal.Private, cardinal.PerShard),
	}
}

func messageParts() []cardinal.Part {
	return []cardinal.Part{
		cardinal.Command[Move](),
		cardinal.Command[Cast](cardinal.Durable()),
		cardinal.Command[Swing](),
		cardinal.Command[Trip](),

		cardinal.Event[Welcome](cardinal.To(func(e Welcome) cardinal.Identity { return e.Identity })),
		cardinal.Event[HeroRevived](cardinal.About(func(e HeroRevived) cardinal.Entity { return e.Hero })),
		cardinal.Event[RunOver](),
	}
}

func systemParts(cfg Config, field *Field) []cardinal.Part {
	kit := Kit()
	seating := Seating{Seats: cfg.Seats, Kit: kit}

	return []cardinal.Part{
		cardinal.Init(Kickoff{Seed: cfg.Seed, DebugCommands: cfg.DebugCommands}),

		// 1. Who is here, and what they ask for.
		cardinal.System(Lobby{Seating: seating}),
		cardinal.System[MoveSystem](),
		cardinal.System(CastSystem{Kit: kit, Field: field}),
		cardinal.System(SwingSystem{Kit: kit}),
		cardinal.System(TripSystem{Chaos: cfg.Chaos}),

		// 2. The world moves, and the field is filled with where it now stands.
		cardinal.System(Spawner{Mobs: cfg.Mobs, PerTick: cfg.SpawnsPerTick, HalfExtent: cfg.HalfExtent}),
		cardinal.System(Steer{HalfExtent: cfg.HalfExtent}),
		cardinal.System(BroadPhase{Field: field}),
	}
}
