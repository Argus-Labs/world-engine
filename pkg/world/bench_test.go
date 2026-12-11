package world_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
)

const rampageMobScale = 200

type benchHealth struct {
	HP    int32
	MaxHP int32
	Armor int32
	Flags uint32
}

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

type benchDirectSys struct {
	Targets []world.Entity
	Op      func(world.Write[benchHealth], []world.Entity)
	HP      world.Write[benchHealth]
}

func (s benchDirectSys) Run(world.Tick) {
	s.Op(s.HP, s.Targets)
}

func setupBenchShard(
	b *testing.B,
	op func(world.Write[benchHealth], []world.Entity),
) *world.Shard {
	b.Helper()

	entities := make([]world.Entity, rampageMobScale)
	mod := world.Module("bench",
		world.Component[benchHealth](world.Public),
		world.System(benchDirectSys{Targets: entities, Op: op}),
	)

	shard, err := world.NewShard(world.ShardOptions{}, mod)
	if err != nil {
		b.Fatal(err)
	}

	for i := range rampageMobScale {
		e, spawnErr := shard.Spawn("world", benchHealth{HP: 100, MaxHP: 100})
		if spawnErr != nil {
			b.Fatal(spawnErr)
		}

		entities[i] = e
	}

	return shard
}

// BenchmarkTableGet compares Read[T].Get across 200 entities against plain Go map and slice baselines.
func BenchmarkTableGet(b *testing.B) {
	b.Run("CardinalReadGet_200", func(b *testing.B) {
		var sink int32

		shard := setupBenchShard(b, func(hp world.Write[benchHealth], targets []world.Entity) {
			var acc int32

			for _, e := range targets {
				if v, ok := hp.Get(e); ok {
					acc += v.HP
				}
			}

			sink = acc
		})

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			if _, err := shard.Tick(world.TickInput{}); err != nil {
				b.Fatal(err)
			}
		}

		_ = sink
	})

	b.Run("PlainGoMapGet_200", func(b *testing.B) {
		m := make(map[world.Entity]benchHealth, rampageMobScale)
		targets := make([]world.Entity, rampageMobScale)

		for i := range rampageMobScale {
			e := world.Entity(uint64(i)<<32 | 1)
			targets[i] = e
			m[e] = benchHealth{HP: 100, MaxHP: 100}
		}

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var acc int32

			for _, e := range targets {
				if v, ok := m[e]; ok {
					acc += v.HP
				}
			}

			sink = acc
		}

		_ = sink
	})

	b.Run("PlainGoSliceIndex_200", func(b *testing.B) {
		s := make([]benchHealth, rampageMobScale)
		for i := range s {
			s[i] = benchHealth{HP: 100, MaxHP: 100}
		}

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var acc int32

			for i := range rampageMobScale {
				acc += s[i].HP
			}

			sink = acc
		}

		_ = sink
	})
}

// BenchmarkTableMut compares Write[T].Mut (including dirty tracking + undo log) across 200 entities
// against plain Go map-of-pointers and slice baselines.
func BenchmarkTableMut(b *testing.B) {
	b.Run("CardinalWriteMut_200", func(b *testing.B) {
		shard := setupBenchShard(b, func(hp world.Write[benchHealth], targets []world.Entity) {
			for _, e := range targets {
				if p := hp.Mut(e); p != nil {
					p.HP--
				}
			}
		})

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			if _, err := shard.Tick(world.TickInput{}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("PlainGoMapPtrMut_200", func(b *testing.B) {
		m := make(map[world.Entity]*benchHealth, rampageMobScale)
		targets := make([]world.Entity, rampageMobScale)

		for i := range rampageMobScale {
			e := world.Entity(uint64(i)<<32 | 1)
			targets[i] = e
			m[e] = &benchHealth{HP: 100, MaxHP: 100}
		}

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			for _, e := range targets {
				if p := m[e]; p != nil {
					p.HP--
				}
			}
		}
	})

	b.Run("PlainGoSliceMut_200", func(b *testing.B) {
		s := make([]benchHealth, rampageMobScale)
		for i := range s {
			s[i] = benchHealth{HP: 100, MaxHP: 100}
		}

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			for i := range s {
				s[i].HP--
			}
		}
	})
}

// benchPos is a component of floats. Every NaN is one value, so its rows are compared and hashed
// float by float and not as a run of bytes: the cost BenchmarkTableMut's integer component does
// not show.
type benchPos struct{ X, Y float32 }

type benchMoveSys struct {
	Targets []world.Entity
	Pos     world.Write[benchPos]
}

func (s benchMoveSys) Run(tick world.Tick) {
	x := float32(tick.Number % 1024)

	for _, e := range s.Targets {
		if p := s.Pos.Mut(e); p != nil {
			p.Y = p.X
			p.X = x
		}
	}
}

// BenchmarkTableMutFloats is BenchmarkTableMut's Cardinal case on a component that holds floats:
// 200 rows changed through Mut every tick, with the commit that compares and hashes them.
func BenchmarkTableMutFloats(b *testing.B) {
	entities := make([]world.Entity, rampageMobScale)

	shard, err := world.NewShard(world.ShardOptions{}, world.Module("bench",
		world.Component[benchPos](world.Public),
		world.System(benchMoveSys{Targets: entities}),
	))
	if err != nil {
		b.Fatal(err)
	}

	for i := range entities {
		entities[i], err = shard.Spawn("world", benchPos{X: float32(i)})
		if err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()

	for range b.N {
		if _, tickErr := shard.Tick(world.TickInput{}); tickErr != nil {
			b.Fatal(tickErr)
		}
	}
}

// BenchmarkTableSet compares Write[T].Set (in-place update) across 200 entities against plain Go map and slice.
func BenchmarkTableSet(b *testing.B) {
	b.Run("CardinalWriteSet_200", func(b *testing.B) {
		shard := setupBenchShard(b, func(hp world.Write[benchHealth], targets []world.Entity) {
			for _, e := range targets {
				hp.Set(e, benchHealth{HP: 99, MaxHP: 100})
			}
		})

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			if _, err := shard.Tick(world.TickInput{}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("PlainGoMapSet_200", func(b *testing.B) {
		m := make(map[world.Entity]benchHealth, rampageMobScale)
		targets := make([]world.Entity, rampageMobScale)

		for i := range rampageMobScale {
			e := world.Entity(uint64(i)<<32 | 1)
			targets[i] = e
			m[e] = benchHealth{HP: 100, MaxHP: 100}
		}

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			for _, e := range targets {
				m[e] = benchHealth{HP: 99, MaxHP: 100}
			}
		}
	})

	b.Run("PlainGoSliceSet_200", func(b *testing.B) {
		s := make([]benchHealth, rampageMobScale)
		for i := range s {
			s[i] = benchHealth{HP: 100, MaxHP: 100}
		}

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			for i := range s {
				s[i] = benchHealth{HP: 99, MaxHP: 100}
			}
		}
	})
}

// BenchmarkTableAll compares Read[T].All() iteration across 200 entities against plain Go map and slice.
func BenchmarkTableAll(b *testing.B) {
	b.Run("CardinalAll_200", func(b *testing.B) {
		var sink int32

		shard := setupBenchShard(b, func(hp world.Write[benchHealth], _ []world.Entity) {
			var acc int32

			for _, v := range hp.All() {
				acc += v.HP
			}

			sink = acc
		})

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			if _, err := shard.Tick(world.TickInput{}); err != nil {
				b.Fatal(err)
			}
		}

		_ = sink
	})

	b.Run("PlainGoMapRange_200", func(b *testing.B) {
		m := make(map[world.Entity]benchHealth, rampageMobScale)
		for i := range rampageMobScale {
			m[world.Entity(uint64(i)<<32|1)] = benchHealth{HP: 100, MaxHP: 100}
		}

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var acc int32

			for _, v := range m {
				acc += v.HP
			}

			sink = acc
		}

		_ = sink
	})

	b.Run("PlainGoSliceRange_200", func(b *testing.B) {
		s := make([]benchHealth, rampageMobScale)
		for i := range s {
			s[i] = benchHealth{HP: 100, MaxHP: 100}
		}

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var acc int32

			for i := range s {
				acc += s[i].HP
			}

			sink = acc
		}

		_ = sink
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
		st := newUndoStore(rampageMobScale, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.log = st.log[:0]
			_ = st.begin()
			idx := i % rampageMobScale
			p := st.mut(idx)
			p.HP--
		}
	})

	b.Run("Overlay_1Write_Commit", func(b *testing.B) {
		st := newOverlayStore(rampageMobScale, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.begin()

			idx := i % rampageMobScale
			v, _ := st.get(idx)
			v.HP--
			st.set(idx, v)
			st.commit()
		}
	})

	b.Run("UndoLog_1Write_Rollback", func(b *testing.B) {
		st := newUndoStore(rampageMobScale, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			mark := st.begin()
			idx := i % rampageMobScale
			p := st.mut(idx)
			p.HP--

			st.rollback(mark)
		}
	})

	b.Run("Overlay_1Write_Rollback", func(b *testing.B) {
		st := newOverlayStore(rampageMobScale, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.begin()

			idx := i % rampageMobScale
			v, _ := st.get(idx)
			v.HP--
			st.set(idx, v)
			st.rollback()
		}
	})

	b.Run("UndoLog_5Writes10Reads_Commit", func(b *testing.B) {
		st := newUndoStore(rampageMobScale, benchHealth{HP: 100, MaxHP: 100})

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.log = st.log[:0]
			_ = st.begin()
			base := i % (rampageMobScale - 10)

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
		st := newOverlayStore(rampageMobScale, benchHealth{HP: 100, MaxHP: 100})

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.begin()

			base := i % (rampageMobScale - 10)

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
		st := newUndoStore(rampageMobScale, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			mark := st.begin()
			base := i % (rampageMobScale - 5)

			for k := range 5 {
				p := st.mut(base + k)
				p.HP--
			}

			st.rollback(mark)
		}
	})

	b.Run("Overlay_5Writes_Rollback", func(b *testing.B) {
		st := newOverlayStore(rampageMobScale, benchHealth{HP: 100, MaxHP: 100})

		b.ReportAllocs()
		b.ResetTimer()

		for i := range b.N {
			st.begin()

			base := i % (rampageMobScale - 5)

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
func cmdBenchShard(b *testing.B, mod world.ModuleDef, targets []world.Entity) *world.Shard {
	b.Helper()

	shard, err := world.NewShard(world.ShardOptions{}, mod)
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
func runCmdBench(b *testing.B, shard *world.Shard, inputs []world.Input, wantOK bool) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()

	in := world.TickInput{Inputs: inputs}

	for range b.N {
		res, err := shard.Tick(in)
		if err != nil {
			b.Fatal(err)
		}

		if res.Replies[0].OK() != wantOK {
			b.Fatalf("unexpected reply %+v", res.Replies[0])
		}
	}

	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(inputs)), "ns/cmd")
}

// BenchmarkCommandSavepointEndToEnd measures real Cmds[T].Each savepoint cost inside a Shard tick.
func BenchmarkCommandSavepointEndToEnd(b *testing.B) {
	const batchSize = 10

	oneWrite := func(fail bool) (*world.Shard, []world.Input) {
		mod := world.Module("cmdbench",
			world.Component[benchHealth](world.Public),
			world.Command[benchCmd](),
			world.System[benchCmdSys](),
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
			world.System[benchFiveWriteSys](),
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
					world.System[benchCmdSys](),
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

// benchEffect is a row on an entity that belongs to another: a DoT on a monster.
type benchEffect struct {
	Target world.Entity
	Power  int64
}

// benchVictim marks the one entity each tick tears down.
type benchVictim struct{ Round uint64 }

type benchTally struct{ Power int64 }

// benchCleanup tears down last tick's victim with the effects on it, then sets up the next one
// with Children effects. With Scan set it finds the effects the way a system without relations
// has to: by reading the whole table. Otherwise it reads the victim's children and lets the
// destroy cascade.
type benchCleanup struct {
	Children int
	Scan     bool

	Victims world.Write[benchVictim]
	Effects world.Write[benchEffect]
	Tally   world.WriteSingleton[benchTally]
	World   world.Entities
}

func (s benchCleanup) Run(tick world.Tick) {
	tally := s.Tally.Mut()

	for victim := range s.Victims.All() {
		if s.Scan {
			for e, effect := range s.Effects.All() {
				if effect.Target == victim {
					tally.Power += effect.Power

					s.World.Destroy(e)
				}
			}
		} else {
			for _, effect := range s.Effects.Of(victim) {
				tally.Power += effect.Power
			}
		}

		s.World.Destroy(victim)
	}

	victim := s.World.Spawn("world")
	s.Victims.Set(victim, benchVictim{Round: uint64(tick.Number)})

	for range s.Children {
		if s.Scan {
			s.Effects.Set(s.World.Spawn("world"), benchEffect{Target: victim, Power: 1})
		} else {
			s.Effects.Set(s.World.SpawnChild(victim), benchEffect{Target: victim, Power: 1})
		}
	}
}

// BenchmarkSubtreeCleanup times one tick that tears down an entity with its child effects and
// builds the next one, in a shard whose effect table also holds the effects of bystanders: 1e3 or
// 1e5 of them. With relations the cost follows the number of children and does not move with the
// size of the table. The scan variant is the same work done by filtering the table, which is what
// Rampage's EnemyCleanupSystem did before the port.
//
// The op includes spawning the next victim and its children, and the commit that removes the rows
// and frees the slots, so it is an upper bound on the cleanup itself.
func BenchmarkSubtreeCleanup(b *testing.B) {
	run := func(b *testing.B, bystanders, children int, scan bool) {
		b.Helper()

		shard, err := world.NewShard(world.ShardOptions{}, world.Module("bench",
			world.Component[benchVictim](),
			world.Component[benchEffect](),
			world.Singleton[benchTally](),
			world.System(benchCleanup{Children: children, Scan: scan}),
		))
		require.NoError(b, err)

		for i := range bystanders / 2 {
			owner, spawnErr := shard.Spawn("world")
			require.NoError(b, spawnErr)

			for range 2 {
				_, spawnErr = shard.SpawnChild(owner, benchEffect{Target: owner, Power: int64(i)})
				require.NoError(b, spawnErr)
			}
		}

		// Let the buffers and the free list reach their steady size.
		for range 4 {
			_, err = shard.Tick(world.TickInput{})
			require.NoError(b, err)
		}

		b.ReportAllocs()

		for b.Loop() {
			if _, tickErr := shard.Tick(world.TickInput{}); tickErr != nil {
				b.Fatal(tickErr)
			}
		}

		b.StopTimer()

		tally, _ := world.GetSingleton[benchTally](shard)
		require.Equal(b, int64(children)*int64(shard.TickNum()-1), tally.Power, "every effect of every victim was read")
	}

	for _, bystanders := range []int{1_000, 100_000} {
		for _, children := range []int{0, 10, 100, 1_000} {
			b.Run(fmt.Sprintf("relations/table=%d/children=%d", bystanders, children), func(b *testing.B) {
				run(b, bystanders, children, false)
			})
		}

		b.Run(fmt.Sprintf("scan/table=%d/children=10", bystanders), func(b *testing.B) {
			run(b, bystanders, 10, true)
		})
	}
}

// benchOfSys reads the effects on Parents through Of, or by scanning the table.
type benchOfSys struct {
	Parents []world.Entity
	Scan    bool

	Effects world.Read[benchEffect]
	Tally   world.WriteSingleton[benchTally]
}

func (s benchOfSys) Run(world.Tick) {
	sum := int64(0)

	for _, parent := range s.Parents {
		if s.Scan {
			for _, effect := range s.Effects.All() {
				if effect.Target == parent {
					sum += effect.Power
				}
			}

			continue
		}

		for _, effect := range s.Effects.Of(parent) {
			sum += effect.Power
		}
	}

	s.Tally.Mut().Power = sum
}

// BenchmarkReadOf times reading the rows on one parent's children, through Of and by scanning,
// in tables of two sizes. The parent has eight children with a row each. ns/op is per parent.
func BenchmarkReadOf(b *testing.B) {
	const parentsPerTick = 64

	for _, rows := range []int{1_000, 100_000} {
		for _, scan := range []bool{false, true} {
			name := "of"
			if scan {
				name = "scan"
			}

			b.Run(fmt.Sprintf("%s/table=%d", name, rows), func(b *testing.B) {
				// The system is bound when the shard is built, so the parents it reads are spawned
				// first, in a shard of the same shape: entity IDs are the same in both.
				var parents []world.Entity

				build := func() *world.Shard {
					shard, err := world.NewShard(world.ShardOptions{}, world.Module("bench",
						world.Component[benchEffect](),
						world.Singleton[benchTally](),
						world.System(benchOfSys{Parents: parents, Scan: scan}),
					))
					require.NoError(b, err)

					var all []world.Entity

					for i := range rows / 8 {
						parent, spawnErr := shard.Spawn("world")
						require.NoError(b, spawnErr)

						all = append(all, parent)

						for range 8 {
							_, spawnErr = shard.SpawnChild(parent, benchEffect{Target: parent, Power: int64(i)})
							require.NoError(b, spawnErr)
						}
					}

					// Parents spread over the whole table.
					picked := make([]world.Entity, parentsPerTick)
					for i := range picked {
						picked[i] = all[(i*7919)%len(all)]
					}

					parents = picked

					return shard
				}

				build()

				shard := build()

				b.ReportAllocs()

				ticks := 0

				for b.Loop() {
					if _, err := shard.Tick(world.TickInput{}); err != nil {
						b.Fatal(err)
					}

					ticks++
				}

				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(ticks*parentsPerTick), "ns/parent")
			})
		}
	}
}
