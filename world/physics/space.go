package physics

import (
	"fmt"
	"runtime"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/world"
)

// The wire names of what a Space registers.
const (
	TransformName      = "physics.Transform2D"
	VelocityName       = "physics.Velocity2D"
	BodyName           = "physics.Body2D"
	ActiveContactsName = "physics.ActiveContacts"
)

// defaultSubSteps is the number of solver sub-steps per step when WithSubSteps is not given.
const defaultSubSteps = 4

// Space is a 2D physics simulation driven from three tables. A game makes one in its factory,
// keeps it in a field, and calls Step once a tick from its Update:
//
//	func NewMatch(reg *world.Registry) *Match {
//		return &Match{Physics: physics.NewSpace(reg, physics.WithGravity(physics.Vec2{Y: -10}))}
//	}
//
//	func (m *Match) Update(ctx *world.Context) {
//		m.Steer(ctx)
//		contacts := m.Physics.Step(ctx)
//		m.Damage(ctx, contacts)
//	}
//
// An entity is simulated while it has a row in all three tables and they pass Validate. The
// tables are the whole truth: the Box2D world behind them is rebuilt from them when a snapshot is
// loaded, and dropped when the run is reset.
type Space struct {
	// Transforms holds the pose of every body. Private unless WithPublicMotion is given.
	Transforms world.Table[Transform2D]
	// Velocities holds the velocity of every body. Private unless WithPublicMotion is given.
	Velocities world.Table[Velocity2D]
	// Bodies holds the parameters and shapes of every body. It is private.
	Bodies world.Table[Body2D]

	contacts world.Var[ActiveContacts]
	eng      engine
	out      Contacts
	cleanup  runtime.Cleanup
}

// SpaceOption configures a Space.
type SpaceOption func(*spaceConfig)

type spaceConfig struct {
	gravity  Vec2
	subSteps int
	workers  int
	public   bool
}

// WithGravity sets the gravity, in metres per second squared. The default, zero, suits a top-down
// game. Both components must be finite.
func WithGravity(g Vec2) SpaceOption {
	return func(c *spaceConfig) { c.gravity = g }
}

// WithSubSteps sets the number of solver sub-steps per step. Zero or less means 4.
func WithSubSteps(n int) SpaceOption {
	return func(c *spaceConfig) { c.subSteps = n }
}

// WithWorkers sets the number of goroutines Box2D may use for a step. Zero or one steps on the
// calling goroutine; values above 64 mean 64. It pays off from several hundred awake bodies up.
// A space with more than one worker parks its goroutines until Close.
func WithWorkers(n int) SpaceOption {
	return func(c *spaceConfig) { c.workers = n }
}

// WithPublicMotion registers Transforms and Velocities as world.Public, so that they replicate
// to every client.
func WithPublicMotion() SpaceOption {
	return func(c *spaceConfig) { c.public = true }
}

// NewSpace registers the physics tables and the space's private ActiveContacts var with reg, and
// the hooks that keep the Box2D world in step with them:
//
//   - OnRestore builds a new Box2D world from the tables, with every body awake;
//   - OnReset drops the Box2D world;
//   - OnDestroy removes the destroyed entity's body at once.
//
// A registry holds at most one Space. NewSpace panics if the gravity is not finite.
func NewSpace(reg *world.Registry, opts ...SpaceOption) *Space {
	cfg := spaceConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}

	if !isFiniteVec(cfg.gravity) {
		panic(fmt.Sprintf("physics: gravity must be finite, got (%v, %v)", cfg.gravity.X, cfg.gravity.Y))
	}

	if cfg.subSteps <= 0 {
		cfg.subSteps = defaultSubSteps
	}

	vis := world.Private
	if cfg.public {
		vis = world.Public
	}

	s := &Space{
		Transforms: world.NewTable[Transform2D](reg, TransformName, vis),
		Velocities: world.NewTable[Velocity2D](reg, VelocityName, vis),
		Bodies:     world.NewTable[Body2D](reg, BodyName),
		contacts:   world.NewVar[ActiveContacts](reg, ActiveContactsName),
		eng: engine{
			gravity:  box2d.Vec2{X: cfg.gravity.X, Y: cfg.gravity.Y},
			subSteps: cfg.subSteps,
			workers:  min(max(cfg.workers, 0), box2d.MaxWorkers),
		},
	}

	reg.OnRestore(func(ctx *world.RestoreContext) { s.rebuild(ctx) })
	reg.OnReset(s.drop)
	reg.OnDestroy(s.eng.remove)

	return s
}

// Attach gives e all three components.
func (s *Space) Attach(e world.Entity, tr Transform2D, vel Velocity2D, pb Body2D) {
	s.Transforms.Set(e, tr)
	s.Velocities.Set(e, vel)
	s.Bodies.Set(e, pb)
}

// Detach removes all three components of e. Its body leaves the simulation at the next Step.
func (s *Space) Detach(e world.Entity) {
	s.Transforms.Delete(e)
	s.Velocities.Delete(e)
	s.Bodies.Delete(e)
}

// Touching returns the pairs of shapes touching after the last step, in pair order. The slice
// belongs to the space: do not modify it.
func (s *Space) Touching() []ContactPair {
	return s.contacts.Get().Pairs
}

// Close destroys the Box2D world and stops its worker goroutines. A game that uses WithWorkers
// calls it from its own Close. The space builds a new world if it is stepped again.
func (s *Space) Close() {
	s.drop()
}

// rebuild drops the Box2D world and builds a new one from the tables, with every body awake.
func (s *Space) rebuild(ctx *world.RestoreContext) {
	s.drop()
	s.ensureWorld()

	s.eng.wakeAll = true
	s.sync(ctx.Log)
	s.eng.wakeAll = false
	s.eng.sleepRequested = false
}

func (s *Space) ensureWorld() {
	if s.eng.world != nil {
		return
	}

	s.eng.ensureWorld()

	if s.eng.workers > 1 {
		// A safety net for a space that is dropped without Close: its worker goroutines stop
		// when the space is collected.
		s.cleanup = runtime.AddCleanup(s, destroyBox2DWorld, s.eng.world)
	}
}

func (s *Space) drop() {
	s.cleanup.Stop()
	s.cleanup = runtime.Cleanup{}
	s.eng.drop()
}

func destroyBox2DWorld(w *box2d.World) {
	w.Destroy()
}
