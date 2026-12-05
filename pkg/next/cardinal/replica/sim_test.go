package replica_test

import (
	"math"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica/internal/rampagesim"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica/replicatest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// sim is a shard of the rampagesim fixture with its generated codecs and a builder: what the
// benchmarks and the bandwidth test drive.
type sim struct {
	tb      testing.TB
	feed    *rampagesim.Feed
	shard   *cardinal.Shard
	catalog *wire.Catalog
	builder *replica.Builder
}

func newSim(tb testing.TB, cfg rampagesim.Config) *sim {
	tb.Helper()

	feed := &rampagesim.Feed{}
	cfg.Feed = feed

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, rampagesim.Module(cfg))
	require.NoError(tb, err)

	catalog, err := wire.BindText(shard.Schema(), rampagesim.WireLock(), rampagesim.WireCodecs()...)
	require.NoError(tb, err)

	// What is measured must be what a game ships: generated codecs, not the reflection ones.
	for _, entry := range catalog.Entries() {
		require.True(tb, entry.Codec.Generated(), "%s has no generated codec", entry.Name)
	}

	builder, err := replica.NewBuilder(shard, catalog)
	require.NoError(tb, err)

	return &sim{tb: tb, feed: feed, shard: shard, catalog: catalog, builder: builder}
}

// slots makes room for n entities.
func (s *sim) slots(n int) {
	for len(s.feed.Entities) < n {
		s.feed.Entities = append(s.feed.Entities, 0)
	}
}

// tick runs the tick the feed describes and empties the feed.
func (s *sim) tick(inputs ...cardinal.Input) cardinal.TickResult {
	result, err := s.shard.Tick(cardinal.TickInput{Inputs: inputs})
	if err != nil {
		s.tb.Fatal(err)
	}

	s.feed.Clear()

	return result
}

// join connects a session with Everything and returns it with a mirror holding its baseline.
func (s *sim) join(identity cardinal.Identity) (replica.SessionID, *replica.Mirror) {
	s.tb.Helper()

	id, err := s.builder.Connect(identity, replica.Everything{})
	require.NoError(s.tb, err)

	parts, err := s.builder.Baseline(id)
	require.NoError(s.tb, err)

	m := replica.NewMirror(s.catalog)
	for _, part := range parts {
		require.NoError(s.tb, m.Apply(part))
	}

	return id, m
}

// requireMirror checks that m holds exactly what viewer may see.
func (s *sim) requireMirror(viewer cardinal.Identity, m *replica.Mirror) {
	s.tb.Helper()

	want := replicatest.Visible(s.shard, s.catalog, viewer, replica.AllEntities())
	require.Empty(s.tb, replicatest.Diff(s.catalog, want, replicatest.Held(m, s.catalog)), "viewer %s", viewer)
}

// TestFixtureBoots: the fixture's shard runs with its generated codecs, and one tick using every
// kind of thing the feed can do reaches the mirrors.
func TestFixtureBoots(t *testing.T) {
	t.Parallel()

	s := newSim(t, rampagesim.Config{Movement: 4, Pacing: 20})
	s.slots(3)

	const player, mob, gone = 0, 1, 2

	one := rampagesim.Viewer(1)

	f := s.feed
	f.Spawns = append(f.Spawns,
		rampagesim.Spawn{Slot: player, Owner: one}, rampagesim.Spawn{Slot: mob}, rampagesim.Spawn{Slot: gone})
	f.Transform = append(f.Transform,
		rampagesim.Set[rampagesim.Transform2D]{Slot: player, Value: rampagesim.Transform2D{Rotation: 1}},
		rampagesim.Set[rampagesim.Transform2D]{Slot: mob, Value: rampagesim.Transform2D{Rotation: 2}},
		rampagesim.Set[rampagesim.Transform2D]{Slot: gone, Value: rampagesim.Transform2D{Rotation: 3}},
	)
	f.Cooldowns = append(f.Cooldowns, rampagesim.Set[rampagesim.Cooldowns]{
		Slot: player, Value: rampagesim.Cooldowns{Remaining: [4]uint32{1, 2, 3, 4}},
	})
	f.Brain = append(f.Brain, rampagesim.Set[rampagesim.Brain]{Slot: mob, Value: rampagesim.Brain{Timer: 9}})

	s.tick()

	zeroID, zero := s.join(rampagesim.Viewer(0))
	oneID, first := s.join(one)

	s.requireMirror(rampagesim.Viewer(0), zero)
	s.requireMirror(one, first)

	// A tick that is no flush tick of the movement tables: a set, an urgent set, a delete, a
	// destroy, an event of each kind and a command.
	target := f.Entities[mob]
	f.Transform = append(f.Transform,
		rampagesim.Set[rampagesim.Transform2D]{Slot: player, Value: rampagesim.Transform2D{Rotation: 10}},
		rampagesim.Set[rampagesim.Transform2D]{Slot: mob, Value: rampagesim.Transform2D{Rotation: 20}},
	)
	f.Urgent = append(f.Urgent, rampagesim.Mark{Slot: player, Table: rampagesim.TableTransform})
	f.Deletes = append(f.Deletes, rampagesim.Mark{Slot: mob, Table: rampagesim.TableBrain})
	f.Destroys = append(f.Destroys, gone)
	f.Hits = append(f.Hits, rampagesim.Hit{Target: target, Amount: 5})
	f.Notices = append(f.Notices, rampagesim.Notice{Dst: 1, Code: 7})
	f.Events = append(f.Events,
		rampagesim.Passed{Type: 3, Body: []byte("abc")},
		rampagesim.Passed{Type: 1, Targeted: true, Dst: 1, Body: []byte("to one")},
	)

	result := s.tick(cardinal.Input{Sender: one, Seq: 5, Body: rampagesim.Move{X: 1}})
	require.NotZero(t, result.Tick%4, "the tick must not be a flush tick")

	frames, err := s.builder.Build(result)
	require.NoError(t, err)
	require.NoError(t, zero.Apply(frameBytes(t, frames, zeroID)))
	require.NoError(t, first.Apply(frameBytes(t, frames, oneID)))

	for _, m := range []*replica.Mirror{zero, first} {
		urgent, _ := replica.Get[rampagesim.Transform2D](m, f.Entities[player])
		assert.InDelta(t, 10.0, urgent.Rotation, 0, "an urgent row travels at once")

		waiting, _ := replica.Get[rampagesim.Transform2D](m, target)
		assert.InDelta(t, 2.0, waiting.Rotation, 0, "any other row of a SyncEvery table waits")

		assert.False(t, replica.Has[rampagesim.Transform2D](m, f.Entities[gone]))
		assert.Equal(t, []rampagesim.Hit{{Target: target, Amount: 5}}, replica.EventsOf[rampagesim.Hit](m))
		assert.Len(t, replica.EventsOf[rampagesim.Ev03](m), 1)
		assert.Zero(t, replica.Len[rampagesim.Brain](m))
	}

	assert.Empty(t, replica.EventsOf[rampagesim.Notice](zero))
	assert.Empty(t, replica.EventsOf[rampagesim.To1](zero))
	assert.Empty(t, zero.Replies())
	assert.Zero(t, replica.Len[rampagesim.Cooldowns](zero))

	assert.Equal(t, []rampagesim.Notice{{Dst: 1, Code: 7}}, replica.EventsOf[rampagesim.Notice](first))
	assert.Len(t, replica.EventsOf[rampagesim.To1](first), 1)
	require.Len(t, first.Replies(), 1)
	assert.True(t, first.Replies()[0].OK())
	assert.Equal(t, uint64(5), first.Replies()[0].Seq)
	assert.Equal(t, 1, replica.Len[rampagesim.Cooldowns](first))
}

// load is the benchmarks' workload: a horde of mobs and a few players in combat. Every count
// below is per tick, with M mobs and P players:
//
//   - every mob and every player moves: its Transform2D and Velocity2D change;
//   - every mob steers: its EnemyFacing changes; and thinks: its Brain, a Private row, changes;
//   - every player's PlayerInputAck changes, and its Cooldowns, an Owner row;
//   - 10 hits land for every 4 players, the rate of the combat example's benchmark: each changes
//     the Health of a different mob and emits a Hit event about it;
//   - one mob in a hundred, and at least one, dies and as many spawn: a destroyed entity's rows
//     are deleted, a new one gets Transform2D, Velocity2D, EnemyFacing, EnemyTag, Health, Brain;
//   - every player sends one Move command, which is answered with one reply;
//   - one player in twenty is sent a Notice event;
//   - the CoopPacing row changes.
//
// With matched set, the shard is declared as M0 experiment 2's matched rates: the movement tables
// SyncEvery(4), CoopPacing SyncEvery(20), and the players' movement rows marked Urgent every
// tick, since today's sync sends players at 20 Hz.
type load struct {
	*sim

	matched bool
	players int
	// mobs holds the slots of the mobs alive now; free holds the slots new mobs go into.
	mobs []int
	free []int
	// died holds the slots freed by the tick being built; they are reused from the next tick on.
	died []int
	// pacing is the slot of the entity that holds CoopPacing.
	pacing int
	moves  []rampagesim.Move
	inputs []cardinal.Input
	ids    []replica.SessionID
}

func newLoad(tb testing.TB, mobs, players int, matched bool) *load {
	tb.Helper()

	var cfg rampagesim.Config
	if matched {
		cfg = rampagesim.Config{Movement: 4, Pacing: 20}
	}

	churn := max(mobs/100, 1)
	l := &load{sim: newSim(tb, cfg), matched: matched, players: players, pacing: players}
	l.slots(players + 1 + mobs + churn)

	l.moves = make([]rampagesim.Move, players)
	f := l.feed

	for p := range players {
		f.Spawns = append(f.Spawns, rampagesim.Spawn{Slot: p, Owner: rampagesim.Viewer(uint32(p))})
		f.PlayerTag = append(f.PlayerTag, rampagesim.Set[rampagesim.PlayerTag]{Slot: p, Value: rampagesim.PlayerTag{
			Nickname: "nick-" + string(rampagesim.Viewer(uint32(p))), PlayerID: string(rampagesim.Viewer(uint32(p))),
			CharacterID: "basic_female", VisualPetID: "none",
		}})
		f.Health = append(f.Health, rampagesim.Set[rampagesim.Health]{
			Slot: p, Value: rampagesim.Health{HP: 100, MaxHP: 100, BaseMaxHP: 100},
		})
	}

	f.Spawns = append(f.Spawns, rampagesim.Spawn{Slot: l.pacing})

	for i := range mobs {
		l.spawnMob(players + 1 + i)
		l.mobs = append(l.mobs, players+1+i)
	}

	for i := range churn {
		l.free = append(l.free, players+1+mobs+i)
	}

	l.fill(0)
	l.tick(l.inputs...)

	for p := range players {
		id, err := l.builder.Connect(rampagesim.Viewer(uint32(p)), replica.Everything{})
		require.NoError(tb, err)

		l.ids = append(l.ids, id)
	}

	return l
}

// spawnMob feeds the spawn of a mob into slot.
func (l *load) spawnMob(slot int) {
	f := l.feed
	f.Spawns = append(f.Spawns, rampagesim.Spawn{Slot: slot})
	f.EnemyTag = append(f.EnemyTag, rampagesim.Set[rampagesim.EnemyTag]{
		Slot: slot, Value: rampagesim.EnemyTag{Type: "slime_weak", Role: "fodder", IsElite: slot%20 == 0},
	})
	f.Health = append(f.Health, rampagesim.Set[rampagesim.Health]{
		Slot: slot, Value: rampagesim.Health{HP: 20, MaxHP: 20},
	})
	l.move(slot, 0, true)
}

// move feeds one tick of movement of the entity in slot.
func (l *load) move(slot int, tick uint64, mob bool) {
	f := l.feed
	at, step := float64(slot)*1.37, float64(tick)*0.0513

	f.Transform = append(f.Transform, rampagesim.Set[rampagesim.Transform2D]{Slot: slot, Value: rampagesim.Transform2D{
		Position: rampagesim.Vec2{X: at + step, Y: at/3 - step}, Rotation: step / 7,
	}})
	f.Velocity = append(f.Velocity, rampagesim.Set[rampagesim.Velocity2D]{Slot: slot, Value: rampagesim.Velocity2D{
		Linear: rampagesim.Vec2{X: 1.02 + step/100, Y: -1.03 - step/100},
	}})

	if !mob {
		return
	}

	f.EnemyFacing = append(f.EnemyFacing, rampagesim.Set[rampagesim.EnemyFacing]{
		Slot: slot, Value: rampagesim.EnemyFacing{AppliedDirX: 0.7 + step/1000, AppliedDirZ: -0.7 - step/1000},
	})
	f.Brain = append(f.Brain, rampagesim.Set[rampagesim.Brain]{
		Slot: slot, Value: rampagesim.Brain{Target: f.Entities[0], Timer: uint32(tick)},
	})
}

// fill feeds the tick after tick and builds its inputs.
func (l *load) fill(tick uint64) {
	f := l.feed
	l.inputs = l.inputs[:0]

	for p := range l.players {
		l.move(p, tick, false)

		f.PlayerInputAck = append(f.PlayerInputAck, rampagesim.Set[rampagesim.PlayerInputAck]{
			Slot: p, Value: rampagesim.PlayerInputAck{LastProcessedInputSeq: uint32(tick + 1)},
		})
		f.Cooldowns = append(f.Cooldowns, rampagesim.Set[rampagesim.Cooldowns]{
			Slot: p, Value: rampagesim.Cooldowns{Remaining: [4]uint32{uint32(tick % 100), 3, 0, uint32(p)}},
		})

		if l.matched {
			f.Urgent = append(f.Urgent,
				rampagesim.Mark{Slot: p, Table: rampagesim.TableTransform},
				rampagesim.Mark{Slot: p, Table: rampagesim.TableVelocity})
		}

		if (tick+uint64(p))%20 == 0 {
			f.Notices = append(f.Notices, rampagesim.Notice{Dst: uint32(p), Code: uint32(tick)})
		}

		l.moves[p] = rampagesim.Move{X: 1, Y: -1, Seq: uint32(tick)}
		l.inputs = append(l.inputs, cardinal.Input{
			Sender: rampagesim.Viewer(uint32(p)), Seq: tick + 1, Body: &l.moves[p],
		})
	}

	f.CoopPacing = append(f.CoopPacing, rampagesim.Set[rampagesim.CoopPacing]{
		Slot: l.pacing, Value: rampagesim.CoopPacing{Round: 1, Phase: "fighting", ElapsedFightingTicks: tick + 1},
	})

	if tick == 0 {
		return // The tick that spawns the mobs: nothing can be said about them yet.
	}

	for _, slot := range l.mobs {
		l.move(slot, tick, true)
	}

	// Hits land on mobs that are spread evenly over the horde, a different lot every tick.
	hits := l.players * 5 / 2
	for k := range hits {
		slot := l.mobs[(int(tick)+k*(len(l.mobs)/hits))%len(l.mobs)]
		f.Health = append(f.Health, rampagesim.Set[rampagesim.Health]{
			Slot: slot, Value: rampagesim.Health{HP: 19 - int(tick%19), MaxHP: 20},
		})
		f.Hits = append(f.Hits, rampagesim.Hit{
			Target: f.Entities[slot], Source: f.Entities[k%l.players], Amount: 25, Crit: k%10 == 0,
		})
	}

	// Deaths and spawns. A slot freed now holds its entity until the tick has run, so it is
	// reused from the next tick on.
	l.free = append(l.free, l.died...)
	l.died = l.died[:0]

	for j := range max(len(l.mobs)/100, 1) {
		at := (int(tick)*7 + j*53) % len(l.mobs)
		dead, born := l.mobs[at], l.free[len(l.free)-1]
		l.free = l.free[:len(l.free)-1]

		f.Destroys = append(f.Destroys, dead)
		l.died = append(l.died, dead)
		l.spawnMob(born)
		l.mobs[at] = born
	}
}

// step feeds and runs one tick.
func (l *load) step() cardinal.TickResult {
	l.fill(uint64(l.shard.TickNum()))

	return l.tick(l.inputs...)
}

// TestLoadIsReplicated: the workload the benchmarks time reaches every client whole, in both of
// its variants. Mirrors are compared on the ticks every table flushes on.
func TestLoadIsReplicated(t *testing.T) {
	t.Parallel()

	for name, matched := range map[string]bool{"20Hz": false, "Matched": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			const mobs, players = 120, 4

			l := newLoad(t, mobs, players, matched)
			mirrors := make([]*replica.Mirror, players)

			for p, id := range l.ids {
				parts, err := l.builder.Baseline(id)
				require.NoError(t, err)

				mirrors[p] = replica.NewMirror(l.catalog)
				for _, part := range parts {
					require.NoError(t, mirrors[p].Apply(part))
				}
			}

			for range 100 {
				result := l.step()

				frames, err := l.builder.Build(result)
				require.NoError(t, err)

				for p, id := range l.ids {
					require.NoError(t, mirrors[p].Apply(frameBytes(t, frames, id)))
					require.Len(t, mirrors[p].Replies(), 1)
					require.Len(t, replica.EventsOf[rampagesim.Hit](mirrors[p]), players*5/2)
					require.Equal(t, mobs, replica.Len[rampagesim.EnemyTag](mirrors[p]), "one mob in, one mob out")

					if result.Tick%20 == 0 {
						l.requireMirror(rampagesim.Viewer(uint32(p)), mirrors[p])
					}
				}
			}
		})
	}
}

// TestBuildAllocatesNothing: once its buffers have grown to the size of the shard's ticks, a
// builder with generated codecs builds a tick's frames without allocating. The test is not
// parallel, so that no other test allocates while it counts, and it asks for the tick that
// allocated least: what the runtime allocates in the background can only add to a count, and an
// allocation per row, per session or per tick would show in every tick.
func TestBuildAllocatesNothing(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

	for name, matched := range map[string]bool{"20Hz": false, "Matched": true} {
		t.Run(name, func(t *testing.T) {
			l := newLoad(t, 200, 4, matched)

			least := uint64(math.MaxUint64)

			var before, after runtime.MemStats

			for tick := range 120 {
				result := l.step()

				runtime.ReadMemStats(&before)

				_, err := l.builder.Build(result)

				runtime.ReadMemStats(&after)
				require.NoError(t, err)

				// The first ticks grow the buffers, and a whole cycle of the slowest table must pass.
				if tick >= 40 {
					least = min(least, after.Mallocs-before.Mallocs)
				}
			}

			assert.Zero(t, least, "allocations in the tick that allocated least")
		})
	}
}
