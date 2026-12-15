package replica_test

import (
	"fmt"
	"math"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/replica"
	"github.com/argus-labs/world-engine/world/replica/replicatest"
	"github.com/argus-labs/world-engine/world/replica/testdata/loadtest"
	"github.com/argus-labs/world-engine/world/wire"
)

// load supplies one command per client and a grid of constantly changing points.
type load struct {
	tb      testing.TB
	shard   *world.World
	catalog *wire.Catalog
	builder *replica.Builder
	ids     []replica.SessionID
	inputs  []world.Input
	// teams is the load's membership, or nil when it has no teams.
	teams *teamOf
}

func newLoad(tb testing.TB, count, players int, matched bool) *load {
	tb.Helper()

	every := 1
	if matched {
		every = 4
	}

	return buildLoad(tb, count, players, every, nil)
}

// newTeamLoad is newLoad, every table sent every tick, with teams as well: count entities more,
// each with a Stat owned by one of the teams' groups in turn, and viewer i on team i%teams.
func newTeamLoad(tb testing.TB, count, players, teams int) *load {
	tb.Helper()

	m := &teamOf{team: make(map[world.Identity]int)}
	for t := range teams {
		m.groups = append(m.groups, []world.Identity{world.GroupIdentity(fmt.Sprintf("team/%d", t))})
	}

	for i := range players {
		m.team[world.PlayerIdentity(fmt.Sprintf("viewer%d", i))] = i % teams
	}

	return buildLoad(tb, count, players, 1, m)
}

// teamOf puts each viewer in its team's group. Its answers are made once, so asking allocates
// nothing.
type teamOf struct {
	groups [][]world.Identity
	team   map[world.Identity]int
}

func (m *teamOf) Groups(viewer world.Identity) []world.Identity {
	t, ok := m.team[viewer]
	if !ok {
		return nil
	}

	return m.groups[t]
}

// switchTeam moves viewer to the next team, between ticks.
func (m *teamOf) switchTeam(viewer world.Identity) {
	m.team[viewer] = (m.team[viewer] + 1) % len(m.groups)
}

func buildLoad(tb testing.TB, count, players, every int, teams *teamOf) *load {
	tb.Helper()

	shard, err := world.New(loadtest.Module(every))
	require.NoError(tb, err)
	catalog, err := wire.BindText(shard.Schema(), loadtest.WireLock(), loadtest.WireCodecs()...)
	require.NoError(tb, err)

	for _, entry := range catalog.Entries() {
		require.True(tb, entry.Codec.Generated(), entry.Name)
	}

	for i := range count {
		_, err = shard.Spawn(world.HostIdentity, loadtest.Point{X: float64(i)})
		require.NoError(tb, err)
	}

	var opts []replica.Option

	if teams != nil {
		opts = append(opts, replica.WithMembership(teams))

		for i := range count {
			_, err = shard.Spawn(teams.groups[i%len(teams.groups)][0], loadtest.Stat{N: i})
			require.NoError(tb, err)
		}
	}

	builder, err := replica.NewBuilder(shard, catalog, opts...)
	require.NoError(tb, err)
	l := &load{tb: tb, shard: shard, catalog: catalog, builder: builder, teams: teams}

	for i := range players {
		viewer := world.PlayerIdentity(fmt.Sprintf("viewer%d", i))
		id, err := builder.Connect(viewer, replica.Everything{})
		require.NoError(tb, err)

		l.ids = append(l.ids, id)
		l.inputs = append(l.inputs, world.Input{Sender: viewer, Body: loadtest.Step{Amount: i + 1}})
	}

	return l
}

func (l *load) step() world.TickResult {
	for i := range l.inputs {
		l.inputs[i].Seq = uint64(l.shard.TickNum()) + 1
	}

	result, err := l.shard.Tick(l.inputs...)
	if err != nil {
		l.tb.Fatal(err)
	}

	return result
}

// mirrors returns a mirror per viewer, each holding its viewer's baseline.
func (l *load) mirrors(t *testing.T) []*replica.Mirror {
	t.Helper()

	mirrors := make([]*replica.Mirror, len(l.ids))

	for p, id := range l.ids {
		parts, err := l.builder.Baseline(id)
		require.NoError(t, err)

		mirrors[p] = replica.NewMirror(l.catalog)
		for _, part := range parts {
			require.NoError(t, mirrors[p].Apply(part))
		}
	}

	return mirrors
}

func (l *load) requireMirror(viewer world.Identity, m *replica.Mirror) {
	l.tb.Helper()

	var heard []world.Identity
	if l.teams != nil {
		heard = l.teams.Groups(viewer)
	}

	want := replicatest.Visible(l.shard, l.catalog, viewer, replica.AllEntities(), heard...)
	require.Empty(l.tb, replicatest.Diff(l.catalog, want, replicatest.Held(m, l.catalog)), "viewer %s", viewer)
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
			mirrors := l.mirrors(t)

			for range 100 {
				result := l.step()

				frames, err := l.builder.Build(result)
				require.NoError(t, err)

				for p, id := range l.ids {
					require.NoError(t, mirrors[p].Apply(frameBytes(t, frames, id)))
					require.Len(t, mirrors[p].Replies(), 1)
					require.Len(t, replica.EventsOf[loadtest.Moved](mirrors[p]), players)
					require.Equal(t, mobs, replica.Len[loadtest.Point](mirrors[p]), "all grid points")

					if result.Tick%4 == 0 {
						l.requireMirror(l.inputs[p].Sender, mirrors[p])
					}
				}
			}
		})
	}
}

// TestTeamLoadIsReplicated: with teams, every client holds its own team's Stat rows and no
// other's, including right after a viewer switches team.
func TestTeamLoadIsReplicated(t *testing.T) {
	t.Parallel()

	const mobs, players, teams = 60, 4, 2

	l := newTeamLoad(t, mobs, players, teams)
	mirrors := l.mirrors(t)

	for tick := range 40 {
		if tick%5 == 4 {
			l.teams.switchTeam(l.inputs[tick%players].Sender)
		}

		frames, err := l.builder.Build(l.step())
		require.NoError(t, err)

		for p, id := range l.ids {
			require.NoError(t, mirrors[p].Apply(frameBytes(t, frames, id)))
			require.Equal(t, mobs/teams, replica.Len[loadtest.Stat](mirrors[p]), "one team's stats")
			l.requireMirror(l.inputs[p].Sender, mirrors[p])
		}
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

	loads := map[string]func(testing.TB) *load{
		"20Hz":    func(tb testing.TB) *load { return newLoad(tb, 200, 4, false) },
		"Matched": func(tb testing.TB) *load { return newLoad(tb, 200, 4, true) },
		"Teams":   func(tb testing.TB) *load { return newTeamLoad(tb, 200, 4, 2) },
	}

	for name, start := range loads {
		t.Run(name, func(t *testing.T) {
			l := start(t)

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
