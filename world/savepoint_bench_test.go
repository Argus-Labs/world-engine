package world_test

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/world"
)

type benchCmd struct {
	Target world.Entity
	Delta  int32
	Fail   bool
}

type benchCmdSys struct {
	Cmds world.Cmds[benchCmd]
	HP   world.Write[benchHealth]
}

func (s benchCmdSys) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[benchCmd]) error {
		hp := s.HP.Mut(c.Body.Target)
		if hp == nil {
			return world.Reject("missing")
		}

		hp.HP -= c.Body.Delta
		if c.Body.Fail {
			return world.Reject("aborted")
		}

		return nil
	})
}

type benchFiveWriteCmd struct {
	Targets [5]world.Entity
	Fail    bool
}

type benchFiveWriteSys struct {
	Cmds world.Cmds[benchFiveWriteCmd]
	HP   world.Write[benchHealth]
}

func (s benchFiveWriteSys) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[benchFiveWriteCmd]) error {
		for _, target := range c.Body.Targets {
			hp := s.HP.Mut(target)
			if hp == nil {
				return world.Reject("missing")
			}

			hp.HP--
		}

		if c.Body.Fail {
			return world.Reject("aborted")
		}

		return nil
	})
}

// overlayTable is a copy-on-write overlay savepoint prototype built solely to benchmark
// Overlay vs Undo Log head-to-head on identical workloads.
type overlayEntry[T any] struct {
	val     T
	deleted bool
}

type overlayStore[T any] struct {
	base    []T
	overlay map[int]overlayEntry[T]
	active  bool
}

func newOverlayStore[T any](n int, init T) *overlayStore[T] {
	base := make([]T, n)
	for i := range base {
		base[i] = init
	}

	return &overlayStore[T]{
		base:    base,
		overlay: make(map[int]overlayEntry[T], 16),
	}
}

func (o *overlayStore[T]) begin() {
	clear(o.overlay)
	o.active = true
}

func (o *overlayStore[T]) get(idx int) (T, bool) {
	if o.active {
		if e, ok := o.overlay[idx]; ok {
			if e.deleted {
				var zero T
				return zero, false
			}

			return e.val, true
		}
	}

	return o.base[idx], true
}

func (o *overlayStore[T]) set(idx int, v T) {
	if o.active {
		o.overlay[idx] = overlayEntry[T]{val: v}
		return
	}

	o.base[idx] = v
}

func (o *overlayStore[T]) commit() {
	for idx, e := range o.overlay {
		if !e.deleted {
			o.base[idx] = e.val
		}
	}

	clear(o.overlay)
	o.active = false
}

func (o *overlayStore[T]) rollback() {
	clear(o.overlay)
	o.active = false
}

// undoStore is the stripped-down undo log counterpart on the same base slice so both
// mechanisms are compared apples-to-apples without unrelated framework overhead.
type undoItem[T any] struct {
	idx int
	old T
}

type undoStore[T any] struct {
	base []T
	log  []undoItem[T]
}

func newUndoStore[T any](n int, init T) *undoStore[T] {
	base := make([]T, n)
	for i := range base {
		base[i] = init
	}

	return &undoStore[T]{
		base: base,
		log:  make([]undoItem[T], 0, 16),
	}
}

func (u *undoStore[T]) begin() int { return len(u.log) }

func (u *undoStore[T]) get(idx int) T { return u.base[idx] }

func (u *undoStore[T]) mut(idx int) *T {
	u.log = append(u.log, undoItem[T]{idx: idx, old: u.base[idx]})
	return &u.base[idx]
}

func (u *undoStore[T]) rollback(mark int) {
	for i := len(u.log) - 1; i >= mark; i-- {
		it := u.log[i]
		u.base[it.idx] = it.old
	}

	u.log = u.log[:mark]
}

// BenchmarkSavepointMechanism compares Undo Log vs Copy-on-Write Overlay directly across
// commit and rollback paths for 1-write and 5-write commands.
func BenchmarkSavepointMechanism(b *testing.B) {
	b.Run("UndoLog_1Write_Commit", func(b *testing.B) {
		st := newUndoStore(benchEntities, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.log = st.log[:0]
			_ = st.begin()
			idx := i % benchEntities
			p := st.mut(idx)
			p.HP--
		}
	})

	b.Run("Overlay_1Write_Commit", func(b *testing.B) {
		st := newOverlayStore(benchEntities, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.begin()

			idx := i % benchEntities
			v, _ := st.get(idx)
			v.HP--
			st.set(idx, v)
			st.commit()
		}
	})

	b.Run("UndoLog_1Write_Rollback", func(b *testing.B) {
		st := newUndoStore(benchEntities, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			mark := st.begin()
			idx := i % benchEntities
			p := st.mut(idx)
			p.HP--

			st.rollback(mark)
		}
	})

	b.Run("Overlay_1Write_Rollback", func(b *testing.B) {
		st := newOverlayStore(benchEntities, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.begin()

			idx := i % benchEntities
			v, _ := st.get(idx)
			v.HP--
			st.set(idx, v)
			st.rollback()
		}
	})

	b.Run("UndoLog_5Writes10Reads_Commit", func(b *testing.B) {
		st := newUndoStore(benchEntities, benchHealth{HP: 100, MaxHP: 100})

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.log = st.log[:0]
			_ = st.begin()
			base := i % (benchEntities - 10)

			var acc int32

			for k := range 10 {
				acc += st.get(base + k).HP
			}

			for k := range 5 {
				p := st.mut(base + k)
				p.HP--
			}

			sink = acc
		}

		_ = sink
	})

	b.Run("Overlay_5Writes10Reads_Commit", func(b *testing.B) {
		st := newOverlayStore(benchEntities, benchHealth{HP: 100, MaxHP: 100})

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.begin()

			base := i % (benchEntities - 10)

			var acc int32

			for k := range 10 {
				v, _ := st.get(base + k)
				acc += v.HP
			}

			for k := range 5 {
				v, _ := st.get(base + k)
				v.HP--
				st.set(base+k, v)
			}

			st.commit()

			sink = acc
		}

		_ = sink
	})

	b.Run("UndoLog_5Writes_Rollback", func(b *testing.B) {
		st := newUndoStore(benchEntities, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			mark := st.begin()
			base := i % (benchEntities - 5)

			for k := range 5 {
				p := st.mut(base + k)
				p.HP--
			}

			st.rollback(mark)
		}
	})

	b.Run("Overlay_5Writes_Rollback", func(b *testing.B) {
		st := newOverlayStore(benchEntities, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.begin()

			base := i % (benchEntities - 5)

			for k := range 5 {
				v, _ := st.get(base + k)
				v.HP--
				st.set(base+k, v)
			}

			st.rollback()
		}
	})
}

// cmdBenchShard builds a shard for the command benchmarks, with one target entity per input.
func cmdBenchShard(b *testing.B, mod world.ModuleDef, targets []world.Entity) *world.World {
	b.Helper()

	shard, err := world.New(mod)
	if err != nil {
		b.Fatal(err)
	}

	for i := range targets {
		targets[i], err = shard.Spawn("world", benchHealth{HP: 100000, MaxHP: 100000})
		if err != nil {
			b.Fatal(err)
		}
	}

	return shard
}

// runCmdBench ticks the shard b.N times with the same batch of inputs. The inputs are built
// once: boxing a command into Input.Body is the host's cost, not the tick's.
func runCmdBench(b *testing.B, shard *world.World, inputs []world.Input, wantOK bool) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()

	in := inputs

	for range b.N {
		res, err := shard.Tick(in...)
		if err != nil {
			b.Fatal(err)
		}

		if res.Replies[0].OK() != wantOK {
			b.Fatalf("unexpected reply %+v", res.Replies[0])
		}
	}

	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(inputs)), "ns/cmd")
}

// BenchmarkCommandSavepointEndToEnd measures real Cmds[T].Each savepoint cost inside a World tick.
func BenchmarkCommandSavepointEndToEnd(b *testing.B) {
	const batchSize = 10

	oneWrite := func(fail bool) (*world.World, []world.Input) {
		mod := world.Module("cmdbench",
			world.Component[benchHealth](world.Public),
			world.Command[benchCmd](),
			world.System(benchCmdSys{}),
		)

		targets := make([]world.Entity, batchSize)
		shard := cmdBenchShard(b, mod, targets)
		inputs := make([]world.Input, batchSize)

		for i := range inputs {
			inputs[i] = world.Input{
				Sender: world.PlayerIdentity("alice"),
				Body:   benchCmd{Target: targets[i], Delta: 1, Fail: fail},
			}
		}

		return shard, inputs
	}

	b.Run("1Write_Commit_PerCmd", func(b *testing.B) {
		shard, inputs := oneWrite(false)
		runCmdBench(b, shard, inputs, true)
	})

	b.Run("1Write_Rollback_PerCmd", func(b *testing.B) {
		shard, inputs := oneWrite(true)
		runCmdBench(b, shard, inputs, false)
	})

	b.Run("5Writes_Rollback_PerCmd", func(b *testing.B) {
		mod := world.Module("cmdbench5",
			world.Component[benchHealth](world.Public),
			world.Command[benchFiveWriteCmd](),
			world.System(benchFiveWriteSys{}),
		)

		var targets [5]world.Entity

		shard := cmdBenchShard(b, mod, targets[:])
		inputs := make([]world.Input, batchSize)

		for i := range inputs {
			inputs[i] = world.Input{
				Sender: world.PlayerIdentity("alice"),
				Body:   benchFiveWriteCmd{Targets: targets, Fail: true},
			}
		}

		runCmdBench(b, shard, inputs, false)
	})
}

// BenchmarkCommandSavepointScaling shows how the cost of one command grows with the number of
// commands in the tick. Opening a savepoint captures every row the system holds a Mut pointer
// to, because the system may write through any of them during the command. When every command
// takes a pointer to a row no earlier command touched, command k captures k-1 rows and the batch
// costs O(n^2) row copies; when the commands share rows the cost stays flat.
func BenchmarkCommandSavepointScaling(b *testing.B) {
	for _, batch := range []int{10, 100, 1000} {
		for _, distinct := range []int{1, 16, batch} {
			if distinct > batch {
				continue
			}

			b.Run(fmt.Sprintf("%dCmds_%dRows", batch, distinct), func(b *testing.B) {
				mod := world.Module("cmdscale",
					world.Component[benchHealth](world.Public),
					world.Command[benchCmd](),
					world.System(benchCmdSys{}),
				)

				targets := make([]world.Entity, distinct)
				shard := cmdBenchShard(b, mod, targets)
				inputs := make([]world.Input, batch)

				for i := range inputs {
					inputs[i] = world.Input{
						Sender: world.PlayerIdentity("alice"),
						Body:   benchCmd{Target: targets[i%distinct], Delta: 1},
					}
				}

				runCmdBench(b, shard, inputs, true)
			})
		}
	}
}
