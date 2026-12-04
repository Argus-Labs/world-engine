package cardinal_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// These tests run a small game whose component, commands, event and system event carry Slices and
// Maps the way game code does, with a named key type and collections nested in Map values. Every
// system edits value copies of what it reads without calling Set: peek systems run before and after
// the game, and each command and system event has a second reader after one that edited its copy.
// Any edit that leaks shows up in the world, in a later reader or in an event.

const (
	ucPlayers = 2
	ucQuestAt = 4 // steps that finish a quest
	ucKeep    = 3 // entries a stack's From and a player's Log keep

	ucReward = 900  // item granted for a finished quest
	ucNoItem = 0xFF // item a peek or a late edit adds, which must never reach the world
)

// ucItemID is a named key type, which a Map stores and restores like its underlying type.
type ucItemID uint16

type ucStack struct {
	Count int32
	From  immutable.Slice[string]
}

type ucPlayer struct {
	Who    uint8
	Items  immutable.Map[ucItemID, ucStack]
	Quests immutable.Map[string, immutable.Slice[uint8]]
	Log    immutable.Slice[string]
}

func (ucPlayer) Name() string { return "uc_player" }

type ucPickup struct {
	Who   uint8
	From  string
	Items immutable.Map[ucItemID, int32] // a count that takes a stack to zero or less removes it
}

func (ucPickup) Name() string { return "uc_pickup" }

type ucProgress struct {
	Who   uint8
	Quest string
	Steps immutable.Slice[uint8]
}

func (ucProgress) Name() string { return "uc_progress" }

type ucInventoryChanged struct {
	Who   uint8
	Items immutable.Map[ucItemID, ucStack]
}

func (ucInventoryChanged) Name() string { return "uc_inventory_changed" }

type ucQuestDone struct {
	Who   uint8
	Quest string
	Steps immutable.Slice[uint8]
}

func (ucQuestDone) Name() string { return "uc_quest_done" }

// ucQuestFinished is the system event the quest system emits for the reward and audit systems.
type ucQuestFinished ucQuestDone

func (ucQuestFinished) Name() string { return "uc_quest_finished" }

type ucHandles struct {
	player   cardinal.Component[ucPlayer]
	pickup   cardinal.Command[ucPickup]
	progress cardinal.Command[ucProgress]
	changed  cardinal.Event[ucInventoryChanged]
	done     cardinal.Event[ucQuestDone]
	finished cardinal.SystemEvent[ucQuestFinished]
}

func (h *ucHandles) find(who uint8) *ucPlayer {
	for _, p := range h.player.All() {
		if p.Who == who%ucPlayers {
			return p
		}
	}

	panic(fmt.Sprintf("player %d was not spawned", who%ucPlayers))
}

func ucRegister(w *cardinal.World) {
	h := &ucHandles{
		player:   w.RegisterComponent[ucPlayer](),
		pickup:   w.RegisterCommand[ucPickup](),
		progress: w.RegisterCommand[ucProgress](),
		changed:  w.RegisterEvent[ucInventoryChanged](),
		done:     w.RegisterEvent[ucQuestDone](),
		finished: w.RegisterSystemEvent[ucQuestFinished](),
	}

	w.AddSystem(func(w *cardinal.World) {
		for who := range uint8(ucPlayers) {
			h.player.Set(w.Create(), ucPlayer{Who: who})
		}
	}, cardinal.WithPhase(cardinal.Init), cardinal.WithName("uc_spawn"))
	w.AddSystem(
		func(*cardinal.World) { ucPeek(h) },
		cardinal.WithPhase(cardinal.PreUpdate),
		cardinal.WithName("uc_peek_before"),
	)

	// Inventory: stack picked-up items, tell clients, then empty this reader's copy of the command.
	w.AddSystem(func(*cardinal.World) {
		for cmd := range h.pickup.All() {
			p := h.find(cmd.Payload.Who)
			for id, n := range cmd.Payload.Items.All() {
				st, _ := p.Items.Get(id)
				if st.Count+n <= 0 {
					p.Items.Delete(id)
					continue
				}

				st.Count += n
				ucAppendCapped(&st.From, cmd.Payload.From)
				p.Items.Set(id, st)
			}

			h.changed.Broadcast(ucInventoryChanged{Who: p.Who, Items: p.Items})

			items := p.Items // a value copy edited after Broadcast must reach neither the event nor the world
			items.Set(ucNoItem, ucStack{Count: 1})
			cmd.Payload.Items.Clear()
		}
	}, cardinal.WithName("uc_inventory"))

	// Quests: add steps and, once a quest has ucQuestAt of them, remove it and emit ucQuestFinished.
	w.AddSystem(func(*cardinal.World) {
		for cmd := range h.progress.All() {
			p := h.find(cmd.Payload.Who)
			steps, _ := p.Quests.Get(cmd.Payload.Quest)

			for v := range cmd.Payload.Steps.Values() {
				steps.Append(v)
			}

			if steps.Len() < ucQuestAt {
				p.Quests.Set(cmd.Payload.Quest, steps)
				continue
			}

			p.Quests.Delete(cmd.Payload.Quest)

			done := ucQuestFinished{Who: p.Who, Quest: cmd.Payload.Quest, Steps: steps}
			h.finished.Emit(done)
			done.Steps.Set(0, 0xEE) // the emitter keeps editing its own value
		}
	}, cardinal.WithName("uc_quests"))

	// Reward: grant an item per finished quest, then edit this reader's copy of the system event.
	w.AddSystem(func(*cardinal.World) {
		for done := range h.finished.All() {
			p := h.find(done.Who)
			st, _ := p.Items.Get(ucReward)
			st.Count += int32(done.Steps.Len())
			ucAppendCapped(&st.From, "quest "+done.Quest)
			p.Items.Set(ucReward, st)
			done.Steps.Set(0, 0xDD)
			done.Steps.Reset()
		}
	}, cardinal.WithName("uc_reward"))

	// Audit and pickup log: the second readers of ucQuestFinished and ucPickup.
	w.AddSystem(func(*cardinal.World) {
		for done := range h.finished.All() {
			h.done.Broadcast(ucQuestDone(done))
		}

		for cmd := range h.pickup.All() {
			p := h.find(cmd.Payload.Who)
			ucAppendCapped(&p.Log, fmt.Sprintf("%s:%d", cmd.Payload.From, cmd.Payload.Items.Len()))
		}
	}, cardinal.WithName("uc_second_readers"))
	w.AddSystem(
		func(*cardinal.World) { ucPeek(h) },
		cardinal.WithPhase(cardinal.PostUpdate),
		cardinal.WithName("uc_peek_after"),
	)
}

// ucAppendCapped appends v to s and keeps the last ucKeep entries.
func ucAppendCapped(s *immutable.Slice[string], v string) {
	s.Append(v)

	if n := s.Len(); n > ucKeep {
		s.Delete(0, n-ucKeep)
	}
}

// ucPeek edits value copies of every collection it reads, at every level, without calling Set.
func ucPeek(h *ucHandles) {
	for cmd := range h.pickup.All() {
		for id := range cmd.Payload.Items.Keys() {
			cmd.Payload.Items.Set(id, -1000)
		}
	}

	for cmd := range h.progress.All() {
		cmd.Payload.Steps.Append(0xEE)
	}

	for _, stored := range h.player.All() {
		p := *stored
		for id, st := range p.Items.All() {
			st.From.Set(0, "peek")
			st.Count = -7
			p.Items.Set(id, st)
		}

		p.Items.Set(ucNoItem, ucStack{Count: 1})

		for name, steps := range p.Quests.All() {
			steps.Append(0xEE)
			p.Quests.Set(name, steps)
		}

		p.Log.Append("peek")
	}
}

// ucGoPlayer and ucGoStack are ucPlayer and ucStack on plain Go maps and slices, for comparison.
type ucGoStack struct {
	Count int32
	From  []string
}

type ucGoPlayer struct {
	Items  map[ucItemID]ucGoStack
	Quests map[string][]uint8
	Log    []string
}

func ucGoItems(items immutable.Map[ucItemID, ucStack]) map[ucItemID]ucGoStack {
	out := map[ucItemID]ucGoStack{}
	for id, st := range items.All() {
		out[id] = ucGoStack{Count: st.Count, From: slices.Collect(st.From.Values())}
	}

	return out
}

func ucRead(t *testing.T, w *cardinaltest.TestWorld) [ucPlayers]ucGoPlayer {
	t.Helper()

	var got [ucPlayers]ucGoPlayer

	n := 0
	for _, p := range w.Component[ucPlayer]().All() {
		n++
		got[p.Who] = ucGoPlayer{
			Items:  ucGoItems(p.Items),
			Quests: map[string][]uint8{},
			Log:    slices.Collect(p.Log.Values()),
		}

		for name, steps := range p.Quests.All() {
			got[p.Who].Quests[name] = slices.Collect(steps.Values())
		}
	}

	require.Equal(t, ucPlayers, n, "players")

	return got
}

func ucItems(items map[ucItemID]int32) immutable.Map[ucItemID, int32] {
	return immutable.MapFrom(maps.All(items))
}

func ucSteps(steps ...uint8) immutable.Slice[uint8] { return immutable.SliceOf(steps...) }

// TestImmutableUseCases_ScriptedTicks checks the world, its events and its system events after each
// tick, then restores a new world from a snapshot and requires both to stay byte-identical.
func TestImmutableUseCases_ScriptedTicks(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, ucRegister)
	noQuests := map[string][]uint8{}
	idle := ucGoPlayer{Items: map[ucItemID]ucGoStack{}, Quests: noQuests}

	w.SendCommand("p0", ucPickup{Who: 0, From: "chest", Items: ucItems(map[ucItemID]int32{1: 2, 2: 1})})
	w.SendCommand("p0", ucPickup{Who: 0, From: "boss", Items: ucItems(map[ucItemID]int32{1: 1})})
	w.SendCommand("p0", ucProgress{Who: 0, Quest: "q", Steps: ucSteps(1, 2, 3)})
	w.Tick()

	require.Equal(t, [ucPlayers]ucGoPlayer{{
		Items:  map[ucItemID]ucGoStack{1: {3, []string{"chest", "boss"}}, 2: {1, []string{"chest"}}},
		Quests: map[string][]uint8{"q": {1, 2, 3}},
		Log:    []string{"chest:2", "boss:1"},
	}, idle}, ucRead(t, w))

	var changed []map[ucItemID]ucGoStack
	for _, sent := range w.Events[ucInventoryChanged]() {
		changed = append(changed, ucGoItems(sent.Payload.Items))
	}

	require.Equal(t, []map[ucItemID]ucGoStack{
		{1: {2, []string{"chest"}}, 2: {1, []string{"chest"}}},
		{1: {3, []string{"chest", "boss"}}, 2: {1, []string{"chest"}}},
	}, changed)

	// Who 2 wraps to player 0, whose quest the fourth step finishes.
	w.SendCommand("p0", ucPickup{Who: 0, From: "trap", Items: ucItems(map[ucItemID]int32{1: -3})})
	w.SendCommand("p0", ucProgress{Who: 2, Quest: "q", Steps: ucSteps(4)})
	w.Tick()

	require.Equal(t, [ucPlayers]ucGoPlayer{{
		Items:  map[ucItemID]ucGoStack{2: {1, []string{"chest"}}, ucReward: {4, []string{"quest q"}}},
		Quests: noQuests,
		Log:    []string{"chest:2", "boss:1", "trap:1"},
	}, idle}, ucRead(t, w))
	require.Len(t, w.Events[ucInventoryChanged](), 1)
	require.Equal(
		t,
		map[ucItemID]ucGoStack{2: {1, []string{"chest"}}},
		ucGoItems(w.Events[ucInventoryChanged]()[0].Payload.Items),
	)

	emitted := w.Emitted[ucQuestFinished]()
	require.Len(t, emitted, 1)
	require.Equal(t, []uint8{1, 2, 3, 4}, slices.Collect(emitted[0].Steps.Values()))

	done := w.Events[ucQuestDone]()
	require.Len(t, done, 1)
	require.Equal(t, "q", done[0].Payload.Quest)
	require.Equal(t, []uint8{1, 2, 3, 4}, slices.Collect(done[0].Payload.Steps.Values()))

	data, err := w.Snapshot()
	require.NoError(t, err)

	restored := cardinaltest.NewTestWorld(t, ucRegister)
	require.NoError(t, restored.Restore(data))
	require.Equal(t, ucRead(t, w), ucRead(t, restored))

	for _, world := range []*cardinaltest.TestWorld{w, restored} {
		world.SendCommand("p1", ucPickup{Who: 1, From: "shop", Items: ucItems(map[ucItemID]int32{5: 1, 6: 2})})
		world.SendCommand("p1", ucProgress{Who: 1, Quest: "r", Steps: ucSteps(9)})
		world.Tick()
	}

	require.Equal(t, ucRead(t, w), ucRead(t, restored))

	live, err := w.Snapshot()
	require.NoError(t, err)
	again, err := restored.Snapshot()
	require.NoError(t, err)
	require.Equal(t, live, again, "the restored world must encode to the live world's bytes")
}

// ucRandomInputs sends a tick's commands. Who ranges past the last player to cover the wrap, and
// every Map is built from a Go map, whose order differs between runs.
func ucRandomInputs(rng *rand.Rand, w *cardinaltest.TestWorld) {
	for range rng.IntN(3) {
		items := map[ucItemID]int32{}
		for range rng.IntN(4) {
			items[ucItemID(rng.IntN(6))] = int32(rng.IntN(9) - 3)
		}

		w.SendCommand(
			"client",
			ucPickup{Who: uint8(rng.IntN(ucPlayers + 1)), From: "chest", Items: ucItems(items)},
		)
	}

	for range rng.IntN(3) {
		var steps immutable.Slice[uint8]
		for range rng.IntN(4) {
			steps.Append(uint8(rng.IntN(200)))
		}

		quest := []string{"q1", "q2", "q3"}[rng.IntN(3)]
		w.SendCommand(
			"client",
			ucProgress{Who: uint8(rng.IntN(ucPlayers + 1)), Quest: quest, Steps: steps},
		)
	}
}

// TestImmutableUseCases_Deterministic runs the game twice. Commands carry Maps built from Go maps,
// whose order differs between the runs, and the state and events must still match after every step.
func TestImmutableUseCases_Deterministic(t *testing.T) {
	t.Parallel()
	cardinaltest.RequireDeterministic(t, ucRegister, func(w *cardinaltest.TestWorld) {
		rng := rand.New(rand.NewPCG(3, 4))
		for range 80 {
			ucRandomInputs(rng, w)
			w.Tick()
		}
	})
}

// TestImmutableUseCases_DST runs the game under DST, which fills every command's collections with
// random values and snapshots, restores and restarts the world at random.
func TestImmutableUseCases_DST(t *testing.T) { //nolint:paralleltest // RunDST sets environment variables.
	cardinaltest.RunDST(t, ucRegister, nil)
}
