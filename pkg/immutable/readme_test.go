package immutable_test

import (
	"go/format"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What README.md says is checked here so it cannot fall behind the library: its two full examples
// are files this package compiles and these tests run, and the copy-on-write rules each have a
// test.

const (
	// readmeExampleHeading opens the section that holds a full example. The README has one in its
	// Slice half and one in its Map half.
	readmeExampleHeading = "### Full example"
	// readmePackage is the package clause of the files the examples are compiled from. The README
	// shows what follows it.
	readmePackage = "package immutable_test\n\n"
)

// readmeFullExamples returns the Go block under each readmeExampleHeading of README.md, in order.
func readmeFullExamples(t *testing.T) []string {
	t.Helper()

	readme, err := os.ReadFile("README.md")
	require.NoError(t, err)

	sections := strings.Split(string(readme), "\n"+readmeExampleHeading+"\n")
	blocks := make([]string, 0, len(sections)-1)

	for _, section := range sections[1:] {
		intro, rest, opened := strings.Cut(section, "```go\n")
		require.True(t, opened, "a %q section of README.md has no Go block", readmeExampleHeading)
		require.NotContains(t, intro, "\n#", "the Go block of a %q section comes before the next heading",
			readmeExampleHeading)

		block, _, closed := strings.Cut(rest, "\n```\n")
		require.True(t, closed, "a Go block of README.md is not closed")
		require.NotEmpty(t, strings.TrimSpace(block))

		blocks = append(blocks, block+"\n")
	}

	return blocks
}

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// TestReadme_FullExamplesAreTheCompiledFiles: each full example in the README is the code of a
// file of this package, so it compiles and the tests below run it. Both sides go through gofmt
// first.
func TestReadme_FullExamplesAreTheCompiledFiles(t *testing.T) {
	t.Parallel()

	files := []string{"readme_slice_example_test.go", "readme_map_example_test.go"}

	blocks := readmeFullExamples(t)
	require.Len(t, blocks, len(files), "README.md has one %q section per example file", readmeExampleHeading)

	for i, name := range files {
		file, err := os.ReadFile(name)
		require.NoError(t, err)

		_, code, found := strings.Cut(string(file), readmePackage)
		require.True(t, found, "%s has no package clause", name)

		compiled, err := format.Source([]byte(readmePackage + code))
		require.NoError(t, err)

		shown, err := format.Source([]byte(readmePackage + blocks[i]))
		require.NoError(t, err, "the full example that README.md shows for %s is not Go", name)

		require.Equal(t, string(compiled), string(shown),
			"README.md and %s show different code: change them together", name)
	}
}

// TestReadme_InventoryExample runs the README's Slice example.
func TestReadme_InventoryExample(t *testing.T) {
	t.Parallel()

	inv := NewInventory()
	log := discardLogger()

	snapshot := func() ([]Item, []string) {
		return slices.Collect(inv.Items.Values()), slices.Collect(inv.Recent.Values())
	}

	// Two pickups of one item make one stack, and the biggest stack goes first. Of the two stacks
	// of one, the map was there first and stays ahead: the sort is stable.
	ev, changed := ApplyPickups(&inv, []Item{
		{ID: "potion", Qty: 2},
		{ID: "golden-key", Qty: 1},
		{ID: "potion", Qty: 3},
	}, log)
	require.True(t, changed)

	items, recent := snapshot()
	require.Equal(t, []Item{{ID: "potion", Qty: 5}, {ID: "map", Qty: 1}, {ID: "golden-key", Qty: 1}}, items)
	require.Equal(t, []string{"potion", "golden-key", "potion"}, recent)

	// The event's three lists were built from copies of one another, and each kept its own order.
	require.Equal(t, InventoryChanged{
		IDs:    immutable.SliceOf("potion", "map", "golden-key"),
		Sorted: immutable.SliceOf("golden-key", "map", "potion"),
		Newest: immutable.SliceOf("potion", "golden-key", "potion"),
		Total:  7,
	}, ev)

	// A quiet tick clears the recent pickups, which is a change.
	ev, changed = ApplyPickups(&inv, nil, log)
	require.True(t, changed)

	items, recent = snapshot()
	require.Len(t, items, 3)
	require.Empty(t, recent)
	require.Zero(t, ev.Newest.Len())
	require.Equal(t, 7, ev.Total)

	// The next one changes nothing.
	_, changed = ApplyPickups(&inv, nil, log)
	require.False(t, changed)

	// Giving the map away empties its stack, which is dropped. The tick after, the map is back,
	// inserted in the first slot and then sorted behind the bigger stack.
	_, changed = ApplyPickups(&inv, []Item{{ID: "map", Qty: -1}}, log)
	require.True(t, changed)

	items, recent = snapshot()
	require.Equal(t, []Item{{ID: "potion", Qty: 5}, {ID: "golden-key", Qty: 1}}, items)
	require.Equal(t, []string{"map"}, recent)

	_, changed = ApplyPickups(&inv, nil, log)
	require.True(t, changed)

	items, _ = snapshot()
	require.Equal(t, []Item{{ID: "potion", Qty: 5}, {ID: "map", Qty: 1}, {ID: "golden-key", Qty: 1}}, items)

	// Only the five newest pickups are kept: the sixth pushes the oldest out.
	var batch []Item
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		batch = append(batch, Item{ID: id, Qty: 1})
	}

	ev, changed = ApplyPickups(&inv, batch, log)
	require.True(t, changed)

	items, recent = snapshot()
	require.Len(t, items, 9)
	require.Equal(t, []string{"b", "c", "d", "e", "f"}, recent)
	require.Equal(t, []string{"f", "e", "d", "c", "b"}, slices.Collect(ev.Newest.Values()))
	require.Equal(t, 13, ev.Total)
}

// TestReadme_ThreatExample runs the README's Map example.
func TestReadme_ThreatExample(t *testing.T) {
	t.Parallel()

	th := NewThreat()
	log := discardLogger()

	snapshot := func() (map[string]int64, []string) {
		return maps.Collect(th.Table.All()), slices.Collect(th.Bans.Keys())
	}

	// A banned attacker is ignored, and damage that healing cancels out leaves no entry. Alice and
	// Bob tie: the smaller key is on top, whatever order the hits came in.
	top, changed := ApplyHits(&th, 1, []Hit{
		{Attacker: "bob", Damage: 30},
		{Attacker: "alice", Damage: 30},
		{Attacker: "tester-1", Damage: 99},
		{Attacker: "carol", Damage: 10},
		{Attacker: "carol", Damage: -10},
	}, log)
	require.True(t, changed)

	table, bans := snapshot()
	require.Equal(t, map[string]int64{"alice": 30, "bob": 30}, table)
	require.Equal(t, []string{"tester-1", "tester-2"}, bans)
	require.Equal(t, "alice", top.Player)
	require.Equal(t, table, maps.Collect(top.Table.All()))

	// A quiet tick changes nothing.
	_, changed = ApplyHits(&th, 2, nil, log)
	require.False(t, changed)

	// The bans end at tick 1000, and a hit from a test account counts from then on.
	_, changed = ApplyHits(&th, 999, nil, log)
	require.False(t, changed)

	_, changed = ApplyHits(&th, 1000, nil, log)
	require.True(t, changed)

	_, bans = snapshot()
	require.Empty(t, bans)

	top, changed = ApplyHits(&th, 1001, []Hit{{Attacker: "tester-1", Damage: 99}}, log)
	require.True(t, changed)
	require.Equal(t, "tester-1", top.Player)
	require.Equal(t, map[string]int64{"alice": 30, "bob": 30, "tester-1": 99}, maps.Collect(top.Table.All()))

	// More than a hundred attackers reset the table.
	hits := make([]Hit, 98)
	for i := range hits {
		hits[i] = Hit{Attacker: "raider-" + strconv.Itoa(i), Damage: 1}
	}

	top, changed = ApplyHits(&th, 1002, hits, log)
	require.True(t, changed)

	table, _ = snapshot()
	require.Empty(t, table)
	require.Empty(t, top.Player)
	require.Empty(t, maps.Collect(top.Table.All()))
}

// TestReadme_CopyIsolation verifies the value-semantics guarantee: plain assignment makes a free
// independent copy of both Slice and Map, and editing either side never mutates the other.
func TestReadme_CopyIsolation(t *testing.T) {
	t.Parallel()

	origSlice := immutable.SliceOf(Item{ID: "map", Qty: 1})
	copySlice := origSlice
	copySlice.Append(Item{ID: "potion", Qty: 2})
	copySlice.Set(0, Item{ID: "edited", Qty: 9})

	assert.Equal(t, []Item{{ID: "map", Qty: 1}}, slices.Collect(origSlice.Values()))
	assert.Equal(t, []Item{{ID: "edited", Qty: 9}, {ID: "potion", Qty: 2}}, slices.Collect(copySlice.Values()))

	origMap := immutable.MapFrom(maps.All(map[string]int64{"alice": 10}))
	copyMap := origMap
	copyMap.Set("alice", 99)
	copyMap.Set("bob", 20)

	assert.Equal(t, map[string]int64{"alice": 10}, maps.Collect(origMap.All()))
	assert.Equal(t, map[string]int64{"alice": 99, "bob": 20}, maps.Collect(copyMap.All()))
}
