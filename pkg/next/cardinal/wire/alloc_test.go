package wire_test

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/internal/kitchen"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
	"github.com/argus-labs/world-engine/pkg/testutils"
)

// combatStateTicks is how long the simulation runs before it is measured.
const combatStateTicks = 300

// combatState runs the combat simulation for combatStateTicks ticks from a fixed seed, so that
// what the benchmarks and the size report measure is the same state every time.
func combatState(t testing.TB) *combatSim {
	t.Helper()

	sim := newCombatSim(t, rand.New(rand.NewPCG(3, 2026)))
	for range combatStateTicks {
		sim.step(t)
	}

	return sim
}

// TestGeneratedCodecsDoNotAllocate: encoding into a buffer that has room, and comparing, allocate
// nothing in generated code, for every type of the fixture and of the combat example, over values
// that hold long lists and maps. AllocsPerRun cannot run in a parallel test, so this one is not.
func TestGeneratedCodecsDoNotAllocate(t *testing.T) {
	r := testutils.NewRand(t)
	fill := &filler{r: r, rawNaN: true}

	var sink bool

	for name, fx := range map[string]*fixture{"kitchen": kitchenFixture(t), "combat": combatFixture(t)} {
		measured := 0

		for i := range fx.generated.Entries() {
			entry := &fx.generated.Entries()[i]
			codec := entry.Codec

			for range 8 {
				val, twin := reflect.New(entry.Type), reflect.New(entry.Type)
				fill.fill(val.Elem())

				// An equal value in storage of its own, so that Equal has to walk all of it.
				encoded := codec.Append(nil, val.UnsafePointer())
				require.NoError(t, codec.DecodeStored(encoded, twin.UnsafePointer()))
				require.True(t, codec.Equal(val.UnsafePointer(), twin.UnsafePointer()))

				p, q := val.UnsafePointer(), twin.UnsafePointer()
				buf := make([]byte, 0, len(encoded)+64)

				require.Zero(t, testing.AllocsPerRun(10, func() { buf = codec.Append(buf[:0], p) }),
					"%s: Append allocates (%d bytes)", entry.Name, len(encoded))
				require.Zero(t, testing.AllocsPerRun(10, func() { sink = codec.Equal(p, q) }),
					"%s: Equal allocates (%d bytes)", entry.Name, len(encoded))

				measured++
			}
		}

		assert.Greater(t, measured, 50, name)
	}

	// The typed codec, as game code holds it.
	shapes, err := wire.CodecFor[kitchen.Shapes](kitchenFixture(t).generated)
	require.NoError(t, err)

	var x, y kitchen.Shapes

	fill.fill(reflect.ValueOf(&x).Elem())
	require.NoError(t, shapes.Row().DecodeStored(shapes.Append(nil, &x), unsafe.Pointer(&y)))

	buf := make([]byte, 0, 1<<16)

	assert.Zero(t, testing.AllocsPerRun(10, func() { buf = shapes.Append(buf[:0], &x) }))
	assert.Zero(t, testing.AllocsPerRun(10, func() { sink = shapes.Equal(&x, &y) }))
	assert.True(t, sink)

	// The rows a running simulation holds.
	sim := combatState(t)
	fx := combatFixture(t)
	view := sim.shard.View()
	rows := 0

	for i := range view.Tables() {
		table := view.Table(i)
		entry, _ := fx.generated.ByType(table.Entry().Type)

		for row := range table.Len() {
			_, ptr := table.Row(row)

			require.Zero(t, testing.AllocsPerRun(5, func() { buf = entry.Codec.Append(buf[:0], ptr) }), entry.Name)
			require.Zero(t, testing.AllocsPerRun(5, func() { sink = entry.Codec.Equal(ptr, ptr) }), entry.Name)

			rows++
		}
	}

	assert.Greater(t, rows, 100)
}

// tableSize is what the rows of one table weigh on the wire.
type tableSize struct {
	name            string
	rows            int
	total, min, max int
}

// combatSizes encodes every row of the simulation's tables with the generated codecs.
func combatSizes(t testing.TB, sim *combatSim, catalog *wire.Catalog) []tableSize {
	t.Helper()

	view := sim.shard.View()
	sizes := make([]tableSize, 0, view.Tables())

	var buf []byte

	for i := range view.Tables() {
		table := view.Table(i)
		entry, ok := catalog.ByType(table.Entry().Type)
		require.True(t, ok)

		size := tableSize{name: entry.Name, rows: table.Len()}

		for row := range table.Len() {
			_, ptr := table.Row(row)
			buf = entry.Codec.Append(buf[:0], ptr)

			if row == 0 || len(buf) < size.min {
				size.min = len(buf)
			}

			size.max = max(size.max, len(buf))
			size.total += len(buf)
		}

		sizes = append(sizes, size)
	}

	slices.SortFunc(sizes, func(x, y tableSize) int { return strings.Compare(x.name, y.name) })

	return sizes
}

// TestCombatBytesPerRow reports how many bytes a row of each combat table takes on the wire, in
// the state the simulation is in after 300 ticks from a fixed seed. Run it with -v for the table.
func TestCombatBytesPerRow(t *testing.T) {
	t.Parallel()

	sim := combatState(t)
	fx := combatFixture(t)

	rows, total := 0, 0

	t.Logf("%-32s %6s %10s %6s %6s", "table", "rows", "bytes/row", "min", "max")

	for _, size := range combatSizes(t, sim, fx.generated) {
		if size.rows == 0 {
			t.Logf("%-32s %6d %10s %6s %6s", size.name, 0, "-", "-", "-")
			continue
		}

		t.Logf(
			"%-32s %6d %10.1f %6d %6d",
			size.name,
			size.rows,
			float64(size.total)/float64(size.rows),
			size.min,
			size.max,
		)

		rows += size.rows
		total += size.total
	}

	snapshot, err := wire.EncodeState(fx.generated, sim.shard.View())
	require.NoError(t, err)

	t.Logf("%d rows, %d bytes of rows (%.1f bytes/row); snapshot %d bytes for %d entity slots",
		rows, total, float64(total)/float64(rows), len(snapshot), sim.shard.View().EntitySlots())

	require.Greater(t, rows, 100)

	// Zero-valued fields are not written: a row never costs more than its fields do in memory
	// plus a tag each, and an all-zero row costs nothing.
	var zero combat.Velocity

	velocity, err := wire.CodecFor[combat.Velocity](fx.generated)
	require.NoError(t, err)
	assert.Empty(t, velocity.Append(nil, &zero))

	assert.Equal(t, cardinal.TickNum(combatStateTicks), sim.shard.TickNum())
}
