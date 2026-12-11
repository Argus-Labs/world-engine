package immutable_test

import (
	"go/format"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/worldtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What README.md says about Cardinal is checked here, so that it cannot fall behind the framework:
// its two full examples are files this package compiles and these tests run, and the rules it
// states (what a shard refuses, when an edit is stored) each have a test.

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

// TestReadme_FullExamplesAreTheCompiledFiles: each full example in the README is the code of a
// file of this package, so it compiles against the framework it imports and the tests below run
// it. Both sides go through gofmt first. That leaves the README free in what gofmt decides and
// nothing else: spacing, and the order of the imports, which moves when an import path is renamed
// and the Go files are reformatted.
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

	w := worldtest.New(t, InventoryModule())
	alice := w.Player("alice")
	bag := w.Spawn(alice, NewInventory())

	inventory := func() ([]Item, []string) {
		inv, ok := worldtest.Get[Inventory](w, bag)
		require.True(t, ok)

		return slices.Collect(inv.Items.Values()), slices.Collect(inv.Recent.Values())
	}
	pickup := func(id string, qty int) {
		w.Send(alice, Pickup{Item: Item{ID: id, Qty: qty}})
	}

	// The example says how its types are named.
	names := make([]string, 0, 3)
	for _, entry := range w.Shard().Schema() {
		names = append(names, entry.Name)
	}

	require.Equal(t, []string{"inventory.Inventory", "inventory.Pickup", "inventory.InventoryChanged"}, names)

	// Two pickups of one item make one stack, and the biggest stack goes first. Of the two stacks
	// of one, the map was there first and stays ahead: the sort is stable.
	pickup("potion", 2)
	pickup("golden-key", 1)
	pickup("potion", 3)
	w.Tick()

	items, recent := inventory()
	require.Equal(t, []Item{{ID: "potion", Qty: 5}, {ID: "map", Qty: 1}, {ID: "golden-key", Qty: 1}}, items)
	require.Equal(t, []string{"potion", "golden-key", "potion"}, recent)

	// The event's three lists were built from copies of one another, and each kept its own order.
	require.Equal(t, []InventoryChanged{{
		IDs:    immutable.SliceOf("potion", "map", "golden-key"),
		Sorted: immutable.SliceOf("golden-key", "map", "potion"),
		Newest: immutable.SliceOf("potion", "golden-key", "potion"),
		Total:  7,
	}}, worldtest.Events[InventoryChanged](w))

	// A quiet tick clears the recent pickups, which is a change.
	w.Tick()

	items, recent = inventory()
	require.Len(t, items, 3)
	require.Empty(t, recent)

	changed := worldtest.Events[InventoryChanged](w)
	require.Len(t, changed, 1)
	require.Zero(t, changed[0].Newest.Len())
	require.Equal(t, 7, changed[0].Total)

	// The next one changes nothing: the system stores nothing and sends nothing.
	w.Tick()
	require.Empty(t, worldtest.Events[InventoryChanged](w))
	require.Empty(t, w.Changes().Tables)

	// Giving the map away empties its stack, which is dropped. The tick after, the map is back,
	// inserted in the first slot and then sorted behind the bigger stack.
	pickup("map", -1)
	w.Tick()

	items, recent = inventory()
	require.Equal(t, []Item{{ID: "potion", Qty: 5}, {ID: "golden-key", Qty: 1}}, items)
	require.Equal(t, []string{"map"}, recent)

	w.Tick()

	items, _ = inventory()
	require.Equal(t, []Item{{ID: "potion", Qty: 5}, {ID: "map", Qty: 1}, {ID: "golden-key", Qty: 1}}, items)

	// Only the five newest pickups are kept: the sixth pushes the oldest out.
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		pickup(id, 1)
	}

	w.Tick()

	items, recent = inventory()
	require.Len(t, items, 9)
	require.Equal(t, []string{"b", "c", "d", "e", "f"}, recent)

	changed = worldtest.Events[InventoryChanged](w)
	require.Len(t, changed, 1)
	require.Equal(t, []string{"f", "e", "d", "c", "b"}, slices.Collect(changed[0].Newest.Values()))
	require.Equal(t, 13, changed[0].Total)
}

// TestReadme_ThreatExample runs the README's Map example.
func TestReadme_ThreatExample(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, ThreatModule())
	alice := w.Player("alice")
	boss := w.Spawn(world.HostIdentity, NewThreat())

	threat := func() (map[string]int64, []string) {
		th, ok := worldtest.Get[Threat](w, boss)
		require.True(t, ok)

		return maps.Collect(th.Table.All()), slices.Collect(th.Bans.Keys())
	}
	top := func() (string, map[string]int64) {
		sent := worldtest.Events[TopThreat](w)
		require.Len(t, sent, 1)

		return sent[0].Player, maps.Collect(sent[0].Table.All())
	}

	// A banned attacker is ignored, and damage that healing cancels out leaves no entry. Alice and
	// Bob tie: the smaller key is on top, whatever order the hits came in.
	w.Send(alice, Hit{Attacker: "bob", Damage: 30})
	w.Send(alice, Hit{Attacker: "alice", Damage: 30})
	w.Send(alice, Hit{Attacker: "tester-1", Damage: 99})
	w.Send(alice, Hit{Attacker: "carol", Damage: 10})
	w.Send(alice, Hit{Attacker: "carol", Damage: -10})
	w.Tick()

	table, bans := threat()
	require.Equal(t, map[string]int64{"alice": 30, "bob": 30}, table)
	require.Equal(t, []string{"tester-1", "tester-2"}, bans)

	player, sent := top()
	require.Equal(t, "alice", player)
	require.Equal(t, table, sent)

	// A quiet tick changes nothing: the system stores nothing and sends nothing.
	w.Tick()
	require.Empty(t, worldtest.Events[TopThreat](w))
	require.Empty(t, w.Changes().Tables)

	// The bans end at tick 1000, and a hit from a test account counts from then on.
	w.TickN(997)
	require.EqualValues(t, 999, w.TickNum())
	require.Empty(t, worldtest.Events[TopThreat](w))

	w.Tick()

	_, bans = threat()
	require.Empty(t, bans)
	require.Len(t, worldtest.Events[TopThreat](w), 1)

	w.Send(alice, Hit{Attacker: "tester-1", Damage: 99})
	w.Tick()

	player, sent = top()
	require.Equal(t, "tester-1", player)
	require.Equal(t, map[string]int64{"alice": 30, "bob": 30, "tester-1": 99}, sent)

	// More than a hundred attackers reset the table.
	for i := range 98 {
		w.Send(alice, Hit{Attacker: "raider-" + strconv.Itoa(i), Damage: 1})
	}

	w.Tick()

	table, _ = threat()
	require.Empty(t, table)

	player, sent = top()
	require.Empty(t, player)
	require.Empty(t, sent)
}

type readmePlainSlice struct{ Items []Item }

type readmePlainMap struct{ Table map[string]int64 }

type readmePointers struct{ Items immutable.Slice[*Item] }

type readmeTimes struct{ Seen immutable.Slice[time.Time] }

// TestReadme_WhatAShardRefuses: the README's "When to use it" sections say a registered type may
// not hold a plain slice or map, nor a Slice of something that is not a value, and that NewShard
// is what says so.
func TestReadme_WhatAShardRefuses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		part world.Part
		why  string
	}{
		{world.Component[readmePlainSlice](), "readmePlainSlice.Items is a raw slice; use world.List"},
		{world.Event[readmePlainSlice](), "readmePlainSlice.Items is a raw slice; use world.List"},
		{world.Component[readmePlainMap](), "readmePlainMap.Table is a raw map; use world.Map"},
		{world.Singleton[readmePlainMap](), "readmePlainMap.Table is a raw map; use world.Map"},
		{world.Component[readmePointers](), "readmePointers.Items[] is a pointer"},
	} {
		_, err := world.NewShard(world.ShardOptions{}, world.Module("readme", tc.part))
		require.ErrorIs(t, err, world.ErrNotValueClosed, tc.why)
		require.ErrorContains(t, err, tc.why)
	}

	// time.Time holds a pointer behind fields no codec can read, and the unexported field is
	// found first.
	_, err := world.NewShard(world.ShardOptions{}, world.Module("readme", world.Component[readmeTimes]()))
	require.ErrorIs(t, err, world.ErrUnexportedStateField)

	// The same lists and tables as List and Map are accepted, under either name.
	_, err = world.NewShard(world.ShardOptions{}, world.Module("readme",
		world.Component[Inventory](),
		world.Component[Threat](),
		world.Singleton[world.List[Item]](),
		world.Event[world.Map[string, int64]](),
	))
	require.NoError(t, err)

	var (
		list  world.List[Item]
		table world.Map[string, int64]
	)

	assert.IsType(t, immutable.Slice[Item]{}, list)
	assert.IsType(t, immutable.Map[string, int64]{}, table)
	assert.Equal(t, immutable.SliceOf(Item{ID: "map"}), world.ListOf(Item{ID: "map"}))
}

// readmeEdits makes the edits the README's "edit, then Set" rule is about, each on the inventory
// whose first item names it.
type readmeEdits struct {
	Inventories world.Write[Inventory]
}

func (s readmeEdits) Run(world.Tick) {
	stored, late := Item{ID: "stored"}, Item{ID: "late"}

	for e, inv := range s.Inventories.All() {
		switch inv.Items.At(0).ID {
		case "never set":
			inv.Items.Append(late)
		case "get, never set":
			got, _ := s.Inventories.Get(e)
			got.Items.Append(late)
		case "set":
			inv.Items.Append(stored)
			s.Inventories.Set(e, inv)
			inv.Items.Append(late)
		case "mut":
			s.Inventories.Mut(e).Items.Append(stored)
		}
	}
}

// TestReadme_EditThenSet: an edit of a copy is stored by Set and not before, an edit after Set
// is not stored, and an edit through Mut is the row.
func TestReadme_EditThenSet(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, world.Module("readme",
		world.Component[Inventory](),
		world.System[readmeEdits](),
	))

	rows := make(map[string]world.Entity)
	for _, name := range []string{"never set", "get, never set", "set", "mut"} {
		rows[name] = w.Spawn(world.HostIdentity, Inventory{Items: immutable.SliceOf(Item{ID: name})})
	}

	w.Tick()

	for name, want := range map[string][]Item{
		"never set":      {{ID: "never set"}},
		"get, never set": {{ID: "get, never set"}},
		"set":            {{ID: "set"}, {ID: "stored"}},
		"mut":            {{ID: "mut"}, {ID: "stored"}},
	} {
		inv, ok := worldtest.Get[Inventory](w, rows[name])
		require.True(t, ok)
		assert.Equal(t, want, slices.Collect(inv.Items.Values()), name)
	}
}

// A signal, a queue item, a message to another shard, and what the last reader of the signal saw.
type (
	readmeNote struct{ Tags immutable.Slice[string] }
	readmeJob  struct{ Tags immutable.Slice[string] }
	readmeMail struct{ Tags immutable.Slice[string] }
	readmeSeen struct{ Tags immutable.Slice[string] }
)

// readmeSender sends a value each way a system can, and edits its own copy afterwards. It
// replaces the first element, which is the edit a Go slice would share with what was sent.
type readmeSender struct {
	Events world.Emit[InventoryChanged]
	Notes  world.Send[readmeNote]
	Jobs   world.Push[readmeJob]
	Mail   world.Post[readmeMail]
}

func (s readmeSender) Run(world.Tick) {
	const edited = "edited after sending"

	event := InventoryChanged{IDs: immutable.SliceOf("sent")}
	s.Events.Send(event)
	event.IDs.Set(0, edited)

	note := readmeNote{Tags: immutable.SliceOf("sent")}
	s.Notes.Send(note)
	note.Tags.Set(0, edited)

	job := readmeJob{Tags: immutable.SliceOf("sent")}
	s.Jobs.Push(job)
	job.Tags.Set(0, edited)

	mail := readmeMail{Tags: immutable.SliceOf("sent")}
	s.Mail.To(world.ShardAddress("project", "elsewhere"), mail)
	mail.Tags.Set(0, edited)
}

// readmeFirstReader edits its copy of every note. It is also the system a queue must have to
// drain it, and takes nothing.
type readmeFirstReader struct {
	Notes world.Recv[readmeNote]
	Jobs  world.Drain[readmeJob]
}

func (s readmeFirstReader) Run(world.Tick) {
	for note := range s.Notes.All() {
		note.Tags.Set(0, "edited by a reader")
	}
}

// readmeSecondReader keeps what it reads after the first reader's edit.
type readmeSecondReader struct {
	Notes world.Recv[readmeNote]
	Seen  world.WriteSingleton[readmeSeen]
}

func (s readmeSecondReader) Run(world.Tick) {
	for note := range s.Notes.All() {
		s.Seen.Set(readmeSeen(note))
	}
}

// TestReadme_WhatIsSentIsSafe: editing a value after Emit.Send, Send.Send, Push.Push or Post.To
// does not change what was sent, and one Recv reader's edit does not reach the next reader.
func TestReadme_WhatIsSentIsSafe(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, world.Module("readme",
		world.Singleton[readmeSeen](),
		world.Event[InventoryChanged](),
		world.Signal[readmeNote](),
		world.Queue[readmeJob](),
		world.Outbox[readmeMail](),
		world.System[readmeSender](),
		world.System[readmeFirstReader](),
		world.System[readmeSecondReader](),
	))

	w.Tick()

	sent := immutable.SliceOf("sent")

	assert.Equal(t, []InventoryChanged{{IDs: sent}}, worldtest.Events[InventoryChanged](w))
	assert.Equal(t, []readmeNote{{Tags: sent}}, worldtest.Signals[readmeNote](w))
	assert.Equal(t, readmeSeen{Tags: sent}, worldtest.GetSingleton[readmeSeen](w))
	assert.Equal(t, []readmeJob{{Tags: sent}}, worldtest.Queued[readmeJob](w))

	posted := worldtest.Posted[readmeMail](w)
	require.Len(t, posted, 1)
	assert.Equal(t, readmeMail{Tags: sent}, posted[0].Body)
}
