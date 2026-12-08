package replica_test

import (
	"fmt"
	"math"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica/internal/loadtest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica/replicatest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// load supplies one command per client and a grid of constantly changing points.
type load struct {
	tb      testing.TB
	shard   *cardinal.Shard
	catalog *wire.Catalog
	builder *replica.Builder
	ids     []replica.SessionID
	inputs  []cardinal.Input
}

func newLoad(tb testing.TB, count, players int, matched bool) *load {
	tb.Helper()

	every := 1
	if matched {
		every = 4
	}

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, loadtest.Module(every))
	require.NoError(tb, err)
	catalog, err := wire.BindText(shard.Schema(), loadtest.WireLock(), loadtest.WireCodecs()...)
	require.NoError(tb, err)

	for _, entry := range catalog.Entries() {
		require.True(tb, entry.Codec.Generated(), entry.Name)
	}

	for i := range count {
		_, err = shard.Spawn(cardinal.HostIdentity, loadtest.Point{X: float64(i)})
		require.NoError(tb, err)
	}

	builder, err := replica.NewBuilder(shard, catalog)
	require.NoError(tb, err)
	l := &load{tb: tb, shard: shard, catalog: catalog, builder: builder}

	for i := range players {
		viewer := cardinal.PlayerIdentity(fmt.Sprintf("viewer%d", i))
		id, err := builder.Connect(viewer, replica.Everything{})
		require.NoError(tb, err)

		l.ids = append(l.ids, id)
		l.inputs = append(l.inputs, cardinal.Input{Sender: viewer, Body: loadtest.Step{Amount: i + 1}})
	}

	return l
}

func (l *load) step() cardinal.TickResult {
	for i := range l.inputs {
		l.inputs[i].Seq = uint64(l.shard.TickNum()) + 1
	}

	result, err := l.shard.Tick(cardinal.TickInput{Inputs: l.inputs})
	if err != nil {
		l.tb.Fatal(err)
	}

	return result
}

func (l *load) requireMirror(viewer cardinal.Identity, m *replica.Mirror) {
	l.tb.Helper()
	want := replicatest.Visible(l.shard, l.catalog, viewer, replica.AllEntities())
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
