package physics2d_test

import (
	"fmt"
	"math"
	"reflect"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// Benchmarks of what a snapshot costs a shard that runs physics.
//
// The plugin's world took its own snapshots: every SnapshotRate ticks its Tick encoded the whole
// state. A shard does no I/O. Its host takes the snapshot between two ticks, and on every tick it
// takes one of it also invalidates the shard's resources, so that the live run drops the Box2D
// world on the ticks a recovery would start from. So a snapshot costs physics two things the
// plugin's did not: the copy is taken outside the tick, and the tick after it rebuilds the world.
//
// In BenchmarkSnapshotTick, Checkpoint, the shard's in-memory copy of its whole state, stands in
// for the encoder: it reads every row once and copies it. BenchmarkSnapshotEncode times the
// encoder a host uses, wire.AppendState, on its own.

// snapshotBenchWarmupTicks is how far the scene is driven before anything is measured. The
// bodies are at rest from the start and asleep half a second in.
const snapshotBenchWarmupTicks = 600

// benchRestingScene is the scene of the plugin's snapshot benchmark: a static floor and n dynamic
// circles in the grid of the step benchmark, but at rest: no gravity and a metre between circles,
// so the scene stops changing and the time of an operation does not depend on how many run.
// 0 touching pairs, and no body awake once the warm-up is over.
func benchRestingScene(b *testing.B, n int) *benchShard {
	b.Helper()

	s := benchNewShard(b, benchTickRate, physics.Module(physics.Config{}))

	floor := withFilter(withFriction(box(200, 1), 0.5), 0xFFFF, 0xFFFF, 0)
	floor.Density = 0
	s.spawn(vec(0, -5), physics.Vec2{}, body(physics.BodyTypeStatic, floor))

	ball := withFilter(withRestitution(circle(0.5), 0.2), 0xFFFF, 0xFFFF, 0)
	cols := int(math.Ceil(math.Sqrt(float64(n))))

	for i := range n {
		pos := vec(float64(i%cols)*2-float64(cols), float64(i/cols)*2+5)
		s.spawn(pos, physics.Vec2{}, zeroG(ball))
	}

	s.tickN(snapshotBenchWarmupTicks)
	s.observe()

	return s
}

// BenchmarkSnapshotTick is a whole tick of a host that snapshots every Rate ticks. One operation
// is one shard tick and, on every Rate-th, what the host does for a snapshot: a Checkpoint of the
// state and an invalidation of the shard's resources, which makes the next tick rebuild the
// Box2D world. Rate 1_000_000 never snapshots: the floor a sleeping scene costs. Rate 50 is what
// the plugin's templates used. Rate 1 snapshots, and so rebuilds, on every tick.
//
// Bodies_1000 and Bodies_5000 are the plugin's sizes; 200 and 2,000 are the sizes of the matrix
// in bench_test.go.
func BenchmarkSnapshotTick(b *testing.B) {
	for _, bodies := range []int{200, 1000, 2000, 5000} {
		for _, rate := range []int{1_000_000, 50, 1} {
			b.Run(fmt.Sprintf("Bodies_%d/Rate_%d", bodies, rate), func(b *testing.B) {
				s := benchRestingScene(b, bodies)
				ticks := 0

				for b.Loop() {
					s.tick()

					ticks++
					if ticks%rate == 0 {
						s.shard.Checkpoint()
						s.shard.InvalidateResources()
					}
				}

				s.requireSettled("after the timed ticks")
				s.report(false)
			})
		}
	}
}

// BenchmarkCheckpoint is the copy alone, on the scenes of the matrix: one operation is one
// Checkpoint of the shard. B/op is what the copy allocates: every row with its entity and its
// hash, and the entity store. A List inside a row is shared with the shard, not copied, so the
// shapes of the bodies and the pairs of ActiveContacts are not in that number. "state-bytes"
// counts them too: see benchStateBytes.
func BenchmarkCheckpoint(b *testing.B) {
	benchMatrix(b, func(b *testing.B, s *benchShard) {
		for b.Loop() {
			s.shard.Checkpoint()
		}

		size := benchStateBytes(b, s.shard)

		s.report(false)
		b.ReportMetric(float64(size), "state-bytes")
	})
}

// BenchmarkSnapshotEncode is the encoding of a snapshot alone, on the scenes of the matrix: one
// operation is one wire.AppendState of the shard's state into a buffer that is reused, which is
// how a host that keeps a journal writes a snapshot. The plugin's BenchmarkSnapshotTick timed
// its encoder inside the tick; here the host encodes between two ticks, so the cost of a tick that
// is snapshotted is a tick of BenchmarkSnapshotTick with this in place of the Checkpoint.
// "snapshot-bytes" is the size of the encoding, to set against "state-bytes" of
// BenchmarkCheckpoint.
func BenchmarkSnapshotEncode(b *testing.B) {
	benchMatrix(b, func(b *testing.B, s *benchShard) {
		catalog := stateCatalog(b, s.shard)

		var buf []byte

		for b.Loop() {
			var err error

			buf, err = wire.AppendState(buf[:0], catalog, s.shard.View())
			if err != nil {
				b.Fatal(err)
			}
		}

		s.report(false)
		b.ReportMetric(float64(len(buf)), "snapshot-bytes")
	})
}

// benchStateBytes returns the size in memory of the state a snapshot of the shard has to carry:
// the entity store, every row of every table with its entity, every singleton, and what the
// physics module keeps in lists inside them, which is every body's shapes and the pairs of
// ActiveContacts. It is the size of the values as Go lays them out, not of any encoding of them:
// a wire format would not carry the unused geometry of a shape, for one.
func benchStateBytes(b *testing.B, shard *cardinal.Shard) int {
	b.Helper()

	view := shard.View()
	size := view.EntitySlots() * int(reflect.TypeFor[cardinal.EntitySlot]().Size())

	for i := range view.Tables() {
		table := view.Table(i)
		size += table.Len() * int(reflect.TypeFor[cardinal.Entity]().Size()+table.Entry().Type.Size())
	}

	for i := range view.Singletons() {
		entry, _ := view.Singleton(i)
		size += int(entry.Type.Size())
	}

	shapeSize := int(reflect.TypeFor[physics.ColliderShape]().Size())
	pointSize := int(reflect.TypeFor[physics.Vec2]().Size())

	bodies, ok := view.TableByName(physics.ModuleName + ".PhysicsBody2D")
	if !ok {
		b.Fatal("the shard has no table of physics bodies")
	}

	for _, e := range bodies.Entities() {
		pb, _ := cardinal.Get[physics.PhysicsBody2D](shard, e)
		size += pb.Shapes.Len() * shapeSize

		for shape := range pb.Shapes.Values() {
			size += shape.ChainPoints.Len() * pointSize
		}
	}

	contacts, _ := cardinal.GetSingleton[physics.ActiveContacts](shard)
	size += contacts.Pairs.Len() * int(reflect.TypeFor[physics.ContactPair]().Size())

	return size
}
