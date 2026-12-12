package physics2d

import "github.com/argus-labs/world-engine/pkg/world"

// ModuleName is the name of the module: the prefix of its types' wire names.
const ModuleName = "physics2d"

// Config holds the options of the physics module.
type Config struct {
	// Gravity is the world's gravity, in metres per second squared. Zero suits a top-down game.
	Gravity Vec2
	// SubSteps is the number of solver sub-steps per tick. Zero means 4.
	SubSteps int
	// Workers is the number of goroutines Box2D may use for a step. Zero or one steps on the
	// calling goroutine; values above 64 mean 64. Box2D gives the same bits for every worker
	// count, so this changes how long a step takes and nothing else. It pays off from several
	// hundred awake bodies up.
	Workers int
	// Stage is the stage the step runs in. It must be set when the shard declares stages, and
	// left empty when it does not: the step then runs where the module stands among the shard's
	// modules.
	Stage world.StageName
}

// Module declares the physics module. See the package documentation for where to put the step
// among a game's systems.
func Module(cfg Config) world.ModuleDef {
	systems := []world.Part{
		world.System[step](),
		world.System[drain](),
	}
	if cfg.Stage != "" {
		systems = []world.Part{world.Stage(cfg.Stage, systems...)}
	}

	parts := []world.Part{
		world.Component[Transform2D](world.Public),
		world.Component[Velocity2D](world.Public),
		world.Component[PhysicsBody2D](),
		world.Singleton[ActiveContacts](),
		world.Signal[ContactBegin](),
		world.Signal[ContactEnd](),
		world.Signal[TriggerBegin](),
		world.Signal[TriggerEnd](),
		// A new engine for every shard built from this manifest: a test harness builds two.
		world.Resource(func() *engine { return newEngine(cfg) }),
	}

	return world.Module(ModuleName, append(parts, systems...)...)
}
