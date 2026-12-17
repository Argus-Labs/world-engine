// Package physics is the 2D rigid-body physics module: Box2D (pkg/box2d) driven from component
// tables.
//
// # Using it
//
// Add the module to the world, and give an entity a [Transform2D], a [Velocity2D] and a
// [PhysicsBody2D] to have it simulated:
//
//	w, err := world.NewWithOptions(opts,
//		physics.Module(physics.Config{Gravity: physics.Vec2{Y: -10}}),
//		world.Module("game", world.Component[Hero]()),
//	)
//
// The tables are the whole truth. The module's one system, the step, runs once a tick: it applies
// what the game wrote to the three components since the last step, advances Box2D by one tick,
// writes the new pose, velocity and sleep state of every body that moved back to the tables, and
// sends [ContactBegin], [ContactEnd], [TriggerBegin] and [TriggerEnd] signals. A system that
// holds a [Query] can cast rays and test overlaps against the world the last step left.
//
// To move a body the game writes its components: a velocity to push it, a transform to teleport
// it, a new shape list to reshape it. Velocity2D.Linear is the velocity of the body's centre of
// mass, which is not its origin when its shapes are lopsided.
//
// # What is simulated
//
// An entity is simulated while it has all three components and they pass Validate. One that
// fails is logged once and left out of the simulation, as if it had no body, until its components
// change. Validate holds every number to a range ([MaxCoordinate], [MaxExtent], [MinExtent],
// [MaxSpeed] and the rest) inside which Box2D's arithmetic stays finite and its preconditions
// hold: no component value makes the step panic, and a panic in a system stops the world.
//
// The step holds what it writes to the same rule. A body the simulation carries past
// MaxCoordinate, as one that falls out of the world is, gets its last pose written and is then
// out of the simulation like any other entity whose components are not valid: the game moves it
// back, or destroys it. The step never writes a number that is not finite; should Box2D ever
// produce one, the body is made inactive (Active false) where it last validly was, and logged.
//
// # Where the step runs
//
// Signals reach only the systems scheduled after their sender, and a query sees the world of the
// last step. So the step belongs after the systems that decide how things move this tick and
// before the systems that react to what touched:
//
//	movement, AI      write Velocity2D, teleport, spawn      before the step
//	physics step
//	combat, pickups   Recv the contact signals, hold a Query after the step
//
// With stages, name the step's stage in [Config]. Without them, list the module between the
// modules of the two groups. Whatever a system writes after the step is applied by the next
// tick's step. A system that receives a contact signal and is scheduled before the step is
// refused when the world is built.
//
// The four signals are not events: no client receives them. A game that wants clients to see a
// hit emits an event of its own from the system that handles the signal. Signals of one type come
// out in pair order, the lower entity first in each pair.
//
// # The Box2D world is a cache
//
// The module keeps its Box2D world in a derived resource (world.Derived). It is not in a
// snapshot, a checkpoint or the digest. The simulation drops this cache on every tick a
// snapshot is taken of, when a tick aborts, on a reset, and when state is loaded or restored; the
// step of the next tick then builds a new Box2D world from the tables and steps it, in that same
// tick. Because the live run drops the world on the same ticks a recovery would start from, a run
// restored from a snapshot computes exactly what the run that took it went on to compute: the
// same digest, signals and query results on every tick.
//
// What the rebuild reads, and nothing else: every entity's three components, in entity order,
// and [ActiveContacts], the list of pairs touching after the last step. The list is what lets the
// step tell a pair that is still touching from one that just began: a new Box2D world reports
// every overlap as new. No pair begins twice because of a rebuild, and none ends because of one.
//
// A system that queries before the step, on the tick after the world was dropped, makes the
// rebuild happen then: its query sees the tables as they are at that moment, where on any other
// tick it sees the world as the last step left it. A refused query (degenerate geometry,
// non-finite inputs, or overflowing extents/displacements) returns an empty result immediately
// without triggering that rebuild. The step that follows applies what was written
// in between, as always. A world built by a query inside a command that is then rejected is
// dropped with the command, whatever the command wrote, and the next query builds it again. It may
// hold the command's writes; and even when it does not, the writes after it would reach Box2D
// through the step's sync, where a simulation that never got the command builds its Box2D world
// from the final tables, and the two are not the same. The cost: on the tick after the world was
// dropped, each rejected command whose query builds the world builds it again. With 3,000 bodies,
// 200 such commands take about a second (Argus-Labs/world-engine#1257).
//
// # What a rebuild costs
//
// A rebuilt world is not the world it replaces. Everything Box2D holds beyond what the tables
// say is gone: the solver's accumulated impulses, its contact caches and its sleep timers. That
// is why dropping the world has to be part of the history and cannot be an accident of recovery.
// How much it shows depends on whether a body is asleep.
//
// Bodies that are asleep are built asleep and are not woken. A pile at rest goes through any
// number of rebuilds without moving by one bit and without a signal, and costs no solver time
// afterwards. Box2D does not look at contacts between sleeping bodies, so the step keeps track of
// such a pile itself: when a body of it is woken, removed, disabled, reshaped or changed in type
// or filter, the bodies resting against it are woken as Box2D would have woken them, one tick
// later than a world that was never rebuilt would have. An edit to a sleeping body made on the
// very tick the world is dropped is noticed too ([PhysicsBody2D] carries a stamp of what fell
// asleep), and wakes it. One case is not covered: a static body whose shape or filter is edited
// on the tick the world is dropped does not wake what sleeps on it.
//
// Bodies that are awake and resting on each other when the world is dropped settle again from a
// solver with no history, and move a little. Measured over twenty rebuilds of a scene whose
// bodies were never allowed to sleep (TestRebuildCreepOfAwakePiles): at 60 Hz a stack of ten
// boxes moved up to 2.1 mm in one rebuild and 2.6 mm in all, and the boxes of a pyramid eight wide
// 0.2 mm each on average and 12.6 mm at worst in all. At 20 Hz one rebuild moved a box of the
// stack by up to 15 mm, and a stack of ten that never slept fell over within about five rebuilds.
// The same scenes never rebuilt moved 0.34 mm at most. A game that keeps tall piles awake for
// good (SleepingAllowed false) at a low tick rate should let them sleep.
//
// A body that is awake when the world is dropped starts its wait for sleep again: Box2D puts a
// body to sleep after half a second of stillness, and counts that half second itself, where a
// rebuild cannot see it. A body that had been still for 0.4 s at a rebuild sleeps 0.5 s after it
// and not 0.1 s. It follows that a world rebuilt every half second of simulated time or oftener
// (30 ticks at 60 Hz, 10 at 20 Hz) never lets a body fall asleep by itself; only a body the game
// asks to sleep does (TestRebuildRestartsTheWaitForSleep). The benchmarks of this package take a
// world dropped every 600 ticks, where this costs a settling body half a second of sleep at most.
// Apart from this, a body that is awake and touching nothing is unaffected.
//
// One thing is Box2D's and not a rebuild's: moving a static body does not wake what sleeps on it.
// The sleeper hangs where it slept, and its pair stays in [ActiveContacts] with no end sent,
// until something wakes it. A rebuilt world behaves the same way.
package physics
