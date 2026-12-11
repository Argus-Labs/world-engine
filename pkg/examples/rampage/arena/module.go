package arena

import (
	"github.com/argus-labs/world-engine/pkg/world"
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
func Module(cfg Config, field *Field) world.ModuleDef {
	parts := make([]world.Part, 0, 32)
	parts = append(parts, stateParts()...)
	parts = append(parts, messageParts()...)
	parts = append(parts, systemParts(cfg, field)...)

	return world.Module(ModuleName, parts...)
}

// AfterModule lists the arena's systems that run after combat: they read what combat decided.
func AfterModule(cfg Config) world.ModuleDef {
	return world.Module(AfterModuleName,
		world.System(Tally{RunTicks: cfg.RunTicks}),
		world.System[Medic](),
	)
}

func stateParts() []world.Part {
	return []world.Part{
		world.Component[Hero](world.Owner),
		world.Component[Intent](world.Private),
		// Sent at most every HeadingEvery ticks. A hero's is marked urgent when it turns.
		world.Component[Heading](world.Public, world.SyncEvery(HeadingEvery)),
		world.Component[Mob](world.Private),

		world.Singleton[Wave](world.Public),
		world.Singleton[Director](world.Private),
		// Who is connected outlives a run: the next run's heroes are seated from it.
		world.Singleton[Roster](world.Private, world.PerShard),
	}
}

func messageParts() []world.Part {
	return []world.Part{
		world.Command[Move](),
		world.Command[Cast](world.Durable()),
		world.Command[Swing](),
		world.Command[Trip](),

		world.Event[Welcome](world.To(func(e Welcome) world.Identity { return e.Identity })),
		world.Event[HeroRevived](world.About(func(e HeroRevived) world.Entity { return e.Hero })),
		world.Event[RunOver](),
	}
}

func systemParts(cfg Config, field *Field) []world.Part {
	kit := Kit()
	seating := Seating{Seats: cfg.Seats, Kit: kit}

	return []world.Part{
		world.Init(Kickoff{Seed: cfg.Seed, DebugCommands: cfg.DebugCommands}),

		// 1. Who is here, and what they ask for.
		world.System(Lobby{Seating: seating}),
		world.System[MoveSystem](),
		world.System(CastSystem{Kit: kit, Field: field}),
		world.System(SwingSystem{Kit: kit}),
		world.System(TripSystem{Chaos: cfg.Chaos}),

		// 2. The world moves, and the field is filled with where it now stands.
		world.System(Spawner{Mobs: cfg.Mobs, PerTick: cfg.SpawnsPerTick, HalfExtent: cfg.HalfExtent}),
		world.System(Steer{HalfExtent: cfg.HalfExtent}),
		world.System(BroadPhase{Field: field}),
	}
}
