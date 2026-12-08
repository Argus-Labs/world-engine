package physics2d

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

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
	Stage cardinal.StageName
}

// Module declares the physics module. See the package documentation for where to put the step
// among a game's systems.
func Module(cfg Config) cardinal.ModuleDef {
	systems := []cardinal.Part{
		cardinal.System[step](),
		cardinal.System[drain](),
	}
	if cfg.Stage != "" {
		systems = []cardinal.Part{cardinal.Stage(cfg.Stage, systems...)}
	}

	parts := []cardinal.Part{
		cardinal.Component[Transform2D](cardinal.Public),
		cardinal.Component[Velocity2D](cardinal.Public),
		cardinal.Component[PhysicsBody2D](),
		cardinal.Singleton[ActiveContacts](),
		cardinal.Signal[ContactBegin](),
		cardinal.Signal[ContactEnd](),
		cardinal.Signal[TriggerBegin](),
		cardinal.Signal[TriggerEnd](),
		// A new engine for every shard built from this manifest: a test harness builds two.
		cardinal.Resource(func() *engine { return newEngine(cfg) }),
	}

	return cardinal.Module(ModuleName, append(parts, systems...)...)
}
