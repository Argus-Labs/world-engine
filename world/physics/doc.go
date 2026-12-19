// Package physics is 2D rigid-body physics for a world: Box2D (pkg/box2d) driven from three
// [bag.Table] stores.
//
// # Using it
//
// Make a [bag.Bag] and a [Space] in the game's factory, keep them in fields, and step the space
// once a tick from Update. Give an entity ID a [Transform2D], a [Velocity2D] and a [Body2D] to
// have it simulated:
//
//	func NewMatch(reg *world.Registry) *Match {
//		b := bag.New(reg)
//		return &Match{
//			Bag:     b,
//			Physics: physics.NewSpace(reg, b, physics.WithGravity(physics.Vec2{Y: -10})),
//		}
//	}
//
//	func (m *Match) Init(ctx *world.Context) {
//		ball := m.Bag.Spawn(ctx)
//		m.Physics.Attach(ball, physics.Transform2D{Position: physics.Vec2{Y: 5}}, physics.Velocity2D{},
//			physics.NewBody2D(physics.BodyTypeDynamic, circle))
//	}
//
//	func (m *Match) Update(ctx *world.Context) {
//		m.Steer(ctx)                       // writes Velocity2D, teleports, spawns
//		contacts := m.Physics.Step(ctx)    // applies them, steps Box2D, writes poses back
//		m.Damage(ctx, contacts)            // reacts to what touched, may raycast
//	}
//
// The tables are the whole truth. [Space.Step] applies what the game wrote to the three tables
// since the last step, advances Box2D by one tick, writes the new pose, velocity and sleep state
// of every body that moved back to the tables, and returns the [Contacts] that began and ended.
// [Space.Raycast], [Space.OverlapAABB], [Space.CircleSweep] and [Space.SweepMove] ask the world
// the last step left.
//
// Plain-Go games that do not use [bag.Bag] can construct a self-contained space with
// [NewDirectSpace] instead of [NewSpace]. It manages an internal bag automatically (wiring commit
// compaction, reset and restore hooks on the registry), snapshots both its internal tables and
// active contacts in a single [Space.Encode] / [Space.Decode] call, and pairs with direct body
// helpers ([Space.SetBody], [Space.RemoveBody], [Space.HasBody], [Space.Pos], [Space.SetPos],
// [Space.Vel], [Space.SetVel] and [Space.ForEachMoved]).
//
// To move a body the game writes its components: a velocity to push it, a transform to teleport
// it, a new shape list to reshape it. Velocity2D.Linear is the velocity of the body's centre of
// mass, which is not its origin when its shapes are lopsided. Transforms stay private in the bag
// unless the space is given [WithPublicTransforms], which writes created and moved transforms into
// a caller-owned [world.SyncMap] and deletes destroyed IDs from it.
//
// # What is simulated
//
// An entity is simulated while it has all three components and they pass Validate. One that
// fails is logged once and left out of the simulation, as if it had no body, until its components
// change. Validate holds every number to a range ([MaxCoordinate], [MaxExtent], [MinExtent],
// [MaxSpeed] and the rest) inside which Box2D's arithmetic stays finite and its preconditions
// hold: no component value makes the step panic, and a panic halts the world.
//
// The step holds what it writes to the same rule. A body the simulation carries past
// MaxCoordinate, as one that falls out of the world is, gets its last pose written and is then
// out of the simulation like any other entity whose components are not valid: the game moves it
// back, or destroys it. The step never writes a number that is not finite; should Box2D ever
// produce one, the body is made inactive (Active false) where it last validly was, and logged.
//
// # Contacts
//
// Contacts come back from Step, in pair order, the lower entity ID first in each pair. They are
// not events: no client receives them. A game that wants clients to see a hit emits an event of
// its own from the code that handles the contact.
//
// The space keeps the list of pairs touching after the last step privately ([ActiveContacts]).
// Each step diffs what Box2D holds against it: a pair that enters the list begins, one that
// leaves it ends. A pair one of whose bodies is removed, deactivated, filtered out or destroyed
// ends in the next step. Games implementing [world.Snapshotter] can persist and restore these
// active contacts via [Space.Encode] and [Space.Decode].
//
// # The Box2D world is ephemeral
//
// The Box2D world lives in the Space and in no store. It is built by the first Step, and runs
// continuously from then on: the step applies the tables' changes to it incrementally. The space
// registers three hooks so that it stays in step with the bag and the world:
//
//   - OnRestore (snapshot restore) builds a new Box2D world from the tables, in which every body
//     is awake. Box2D then looks at every contact in the first step, and finds the pairs that were
//     touching: when [Space.Encode] and [Space.Decode] persisted [ActiveContacts] in the snapshot,
//     none of them begins again. What the solver had accumulated (contact impulses, sleep timers)
//     is gone, so a restored pile settles again from a solver with no history and may move by a
//     millimetre or so; bodies that were asleep fall asleep again half a second later.
//   - OnReset drops the Box2D world and clears active contacts along with the bag's tables. The
//     next Step builds a new one, and no end is reported for the wiped pairs.
//   - OnDestroy (on the [bag.Bag]) removes a destroyed entity's body at once and deletes its
//     entry from the public transform map when configured: a query made in the same tick no longer
//     finds it.
//
// A query sees the world as the last Step or restore left it: what the game has written since is
// not in it until the next Step. A space that has not stepped yet answers every query with
// nothing.
//
// # Sleep
//
// Box2D puts a body to sleep after half a second of stillness, and the step writes Awake false
// to its row. A body asked to sleep (Awake written false, or spawned asleep) sleeps where it is
// and loses its velocity. Any other edit of a sleeping body's components wakes it, as does
// removing what it rests on. One thing is Box2D's: moving a static body does not wake what sleeps
// on it. The sleeper hangs where it slept, and its pair stays in ActiveContacts with no end, until
// something wakes it.
package physics
