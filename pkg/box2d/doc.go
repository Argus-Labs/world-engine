// Package box2d is a native Go port of Box2D v3.2.0, the 2D physics engine
// by Erin Catto (https://github.com/erincatto/box2d).
//
// The port targets Box2D v3 rigid-body physics: rigid bodies, the v3
// TGS-soft solver with sub-stepping, all shape types,
// sensors, continuous collision (bullets), and world queries. Source files
// mirror the upstream C files one-to-one so changes can be diffed against
// upstream mechanically. Portions of the collision code are seeded from the
// hand-written ByteArena Go port of Box2D 2.4 (zlib license); see LICENSE.
//
// # Differences from upstream
//
//   - All arithmetic is float64 (upstream is float32).
//   - Worlds are values returned by NewWorld, not entries in a global
//     registry; every b2World_*/b2Body_*/b2Shape_* function is a
//     method on *World.
//   - The upstream task system is ported as an internal goroutine pool
//     (worker_pool.go): WorldDef.WorkerCount selects how many workers
//     World.Step may use (0 means 1, i.e. fully serial), and the World owns
//     its worker goroutines from NewWorld to Destroy. Upstream's
//     user-supplied enqueueTask/finishTask callbacks are NOT exposed.
//
// # Multithreading
//
// With WorldDef.WorkerCount > 1, World.Step fans its parallel stages out to a
// persistent internal worker pool. Unlike upstream — where results may vary
// with the worker count and scheduling — simulation results here are
// BYTE-IDENTICAL for every worker count: work is split into static contiguous
// ascending ranges (a pure function of the item count and worker count,
// no work stealing), per-item arithmetic is unchanged by the split, and every
// per-worker output is merged either order-free (bit-set OR) or in ascending
// worker order, which equals the serial order. WorkerCount is therefore
// purely a throughput knob. It can differ between a live run and a replay
// of the same build on the same architecture. The count is taken as
// given (upstream does not clamp it either): values above the machine's core
// count oversubscribe the scheduler and cost throughput, never correctness.
// Small dispatches engage fewer workers than WorkerCount — each stage has a
// minimum items-per-worker grain (upstream minRange) — so tiny worlds run
// mostly inline no matter how many workers were requested.
//
// Everything outside Step keeps the single-goroutine contract: a World must
// not be stepped, mutated, or queried from two goroutines at once, nor
// queried while Step is running.
//
// User callbacks run concurrently when WorkerCount > 1: the preSolve callback
// (SetPreSolveCallback), the custom filter callback (SetCustomFilterCallback)
// and the friction/restitution mixing callbacks are invoked from pool workers
// during the parallel stages, possibly simultaneously from several
// goroutines. They must be safe to call concurrently and must not mutate
// shared state — a callback that gives scheduling-dependent answers also
// voids the byte-identical-for-every-worker-count guarantee. A callback must
// not call World.Destroy: Destroy from inside a Step callback is rejected (a
// silent no-op in release, an assertion panic in the box2d_asserts build) to
// avoid a pool.close() self-join. See World.Destroy for the rejection's scope,
// including the worker-0 [runtime.Goexit] exclusion.
//
// # Determinism
//
// Identical inputs produce bit-identical simulation results across runs
// of the same build on the same architecture, regardless of worker count.
// Floating-point operations and trigonometric functions may round differently
// on another architecture or with different build settings, including PGO.
//
//   - No Go maps or time sources in the simulation path; iteration orders
//     are explicit and match upstream data structures. The only goroutines
//     are the internal worker pool's (worker_pool.go), whose static
//     partitioning and ordered merges keep every iteration order equal to
//     the serial one (see Multithreading above).
//   - Exactly one sort runs in the simulation path: the per-sensor overlap
//     sort in sensor.go (upstream sorts the same array with qsort). Its
//     comparator is a total order over the (shapeID, generation) visitor key,
//     so the unstable sort still produces a unique result. No other code in
//     the step may sort.
//
// # Profile-guided optimization
//
// The package ships a committed CPU profile, default.pgo, merged from the
// step benchmarks in bench_test.go (mixed-shape rain at 1000 and 5000
// bodies at WorkerCount 1 and the full core count, plus the pyramid stack
// at WorkerCount 1). Go applies PGO where the final binary is built,
// so the file does not act on this package by itself: library consumers who
// want PGO-shaped codegen for the engine put a profile named default.pgo in
// their own main package directory (ideally collected from production runs
// of their game, which then also covers their own hot code) or build with
// -pgo=<file>. This package's own tests and benchmarks opt in the same way:
// go test -pgo=default.pgo — the profile is not picked up automatically for
// a library's test binary.
package box2d
