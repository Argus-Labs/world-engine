package world_test

import (
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type playerRow struct {
	Name  string
	HP    int32
	Items []string
}

type matchVar struct {
	Round uint32
	Tags  []string
}

type handData struct {
	Cards []int32
}

type (
	cmdJoin   struct{ Name string }
	cmdDamage struct {
		ID     world.ID
		Amount int32
	}
	cmdUnused   struct{ X int32 }
	cmdAliasBug struct{ ID world.ID }
	cmdReset    struct{}
	hostAssign  struct{ Note string }
	evNotice    struct{ Msg string }
)

type testGame struct {
	privateOrder *world.Map[world.ID, int]
	notes        []string
	initCount    int
	resetCount   int
	restoreCount int
	lastWall     time.Time

	Players world.SyncMap[world.ID, playerRow]
	Match   world.SyncVar[matchVar]
	Hands   world.SyncPlayer[handData]

	Join     world.Command[cmdJoin]
	Damage   world.Command[cmdDamage]
	Unused   world.Command[cmdUnused]
	AliasBug world.Command[cmdAliasBug]
	Reset    world.Command[cmdReset]
	Assign   world.Input[hostAssign]
	Notice   world.Event[evNotice]
}

func newTestGame(reg *world.Registry) *testGame {
	g := &testGame{
		privateOrder: world.NewMap[world.ID, int](reg),
		Players:      world.NewSyncMap[world.ID, playerRow](reg, "game.Player"),
		Match:        world.NewSyncVar[matchVar](reg, "game.Match"),
		Hands:        world.NewSyncPlayer[handData](reg, "game.Hand"),
		Join:         world.NewCommand[cmdJoin](reg, "game.Join"),
		Damage:       world.NewCommand[cmdDamage](reg, "game.Damage"),
		Unused:       world.NewCommand[cmdUnused](reg, "game.Unused"),
		AliasBug:     world.NewCommand[cmdAliasBug](reg, "game.AliasBug"),
		Reset:        world.NewCommand[cmdReset](reg, "game.Reset"),
		Assign:       world.NewInput[hostAssign](reg, "host.Assign"),
		Notice:       world.NewEvent[evNotice](reg, "game.Notice"),
	}

	reg.OnReset(func(*world.Context) {
		g.privateOrder.Clear()
	})

	return g
}

func (g *testGame) Init(ctx *world.Context) {
	g.initCount++
	g.Match.Set(matchVar{Round: uint32(g.initCount), Tags: []string{"init"}})

	_ = ctx.NextID() // reserve ID 1 on fresh init
}

func (g *testGame) OnReset(*world.Context) {
	g.resetCount++
	g.notes = nil
}

func (g *testGame) OnRestore(*world.Context) {
	g.restoreCount++
}

func (g *testGame) Snapshot(w io.Writer) error {
	var b []byte

	b = msgpack.AppendArrayHeader(b, len(g.notes))
	for _, n := range g.notes {
		b = msgpack.AppendString(b, n)
	}

	_, err := w.Write(b)

	return err
}

func (g *testGame) Restore(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	rd := msgpack.NewReader(raw)

	n, err := rd.ReadArrayLen()
	if err != nil {
		return err
	}

	g.notes = make([]string, 0, n)
	for range n {
		s, err := rd.ReadString()
		if err != nil {
			return err
		}

		g.notes = append(g.notes, s)
	}

	return nil
}

func (g *testGame) Update(ctx *world.Context) {
	g.lastWall = ctx.WallTime()

	for in := range g.Assign.All(ctx) {
		g.notes = append(g.notes, in.Note)
	}

	for cmd := range g.Join.All(ctx) {
		if cmd.Body.Name == "" {
			cmd.Reject("empty name")
			cmd.Reject("second reject ignored")

			continue
		}

		id := ctx.NextID()
		g.Players.Set(id, playerRow{Name: cmd.Body.Name, HP: 100, Items: []string{"sword"}})
		g.Hands.Set(cmd.Sender, handData{Cards: []int32{1, 2}})
		g.privateOrder.Set(id, int(id))

		g.Notice.Broadcast(ctx, evNotice{Msg: "joined:" + cmd.Body.Name})
		g.Notice.To(ctx, cmd.Sender, evNotice{Msg: "welcome:" + cmd.Body.Name})
	}

	for cmd := range g.Damage.All(ctx) {
		if cmd.Body.Amount < 0 {
			cmd.Fail(errors.New("secret db error"))
			continue
		}

		p, ok := g.Players.Mut(cmd.Body.ID)
		if !ok {
			cmd.Reject("not found")
			continue
		}

		p.HP -= cmd.Body.Amount
		if p.HP <= 0 {
			g.Players.Delete(cmd.Body.ID)
			g.privateOrder.Delete(cmd.Body.ID)
		}
	}

	for cmd := range g.AliasBug.All(ctx) {
		// Intentional bug: mutate slice obtained via Get without Set/Mut.
		row, ok := g.Players.Get(cmd.Body.ID)
		if ok && len(row.Items) > 0 {
			row.Items[0] = "hacked"
		}
	}

	for range g.Reset.All(ctx) {
		ctx.RequestReset()
	}
}

func TestPagedMapPointerStabilityAndInsertionOrder(t *testing.T) {
	t.Parallel()

	m := world.NewMap[int, int](nil)
	m.Set(1, 10)

	ptr, ok := m.Mut(1)
	require.True(t, ok)

	// Insert 200 more keys across multiple 64-entry pages; ptr must remain valid!
	for i := 2; i <= 201; i++ {
		m.Set(i, i*10)
	}

	*ptr = 999

	got, ok := m.Get(1)
	require.True(t, ok)
	assert.Equal(t, 999, got)

	// Delete even keys inside All() loop; insertion order must survive compaction.
	for k := range m.All() {
		if k%2 == 0 {
			m.Delete(k)
		}
	}

	assert.Equal(t, 101, m.Len())
	m.Compact()

	var keys []int
	for k := range m.All() {
		keys = append(keys, k)
	}

	require.Len(t, keys, 101)
	assert.True(t, slices.IsSorted(keys))
	assert.Equal(t, 1, keys[0])
	assert.Equal(t, 201, keys[len(keys)-1])
}

func TestWorldTickCommandsInputsEventsAndOrderIdx(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, newTestGame)
	alice := h.Player("alice")
	bob := h.Player("bob")

	h.Inject(hostAssign{Note: "match-1"})
	h.Send(alice, cmdJoin{Name: ""})
	h.Send(alice, cmdJoin{Name: "Alice"})
	h.Send(bob, cmdJoin{Name: "Bob"})
	h.Send(alice, cmdUnused{X: 5})
	h.Send(bob, cmdDamage{ID: 2, Amount: -1})

	res := h.Tick()

	assert.Equal(t, world.TickNum(1), res.Tick)
	assert.Equal(t, []string{"match-1"}, h.Game().notes)
	assert.False(t, h.Game().lastWall.IsZero())

	// Replies: 5 player commands (host input produces no reply).
	require.Len(t, res.Replies, 5)
	assert.Equal(t, world.ReplyRejected, res.Replies[0].Code)
	assert.Equal(t, "empty name", res.Replies[0].Message, "first verdict is final")
	assert.True(t, res.Replies[1].OK())
	assert.True(t, res.Replies[2].OK())
	assert.Equal(t, world.ReplyUnhandled, res.Replies[3].Code)
	assert.Equal(t, world.ReplyInternal, res.Replies[4].Code)
	assert.Equal(t, "internal error", res.Replies[4].Message, "internal error must be redacted")

	// Ordered events: 4 events stamped 0, 1, 2, 3 interleaving Broadcast and To.
	require.Len(t, res.Events, 4)

	for i, ev := range res.Events {
		assert.Equal(t, uint32(i), ev.OrderIdx)
	}

	assert.Equal(t, world.HostIdentity, res.Events[0].Target)
	assert.Equal(t, alice, res.Events[1].Target)
	assert.Equal(t, world.HostIdentity, res.Events[2].Target)
	assert.Equal(t, bob, res.Events[3].Target)

	decoded := worldtest.Events(h, h.Game().Notice)
	assert.Equal(t, []evNotice{
		{Msg: "joined:Alice"},
		{Msg: "welcome:Alice"},
		{Msg: "joined:Bob"},
		{Msg: "welcome:Bob"},
	}, decoded)
}

func TestWorldTestAliasingAuditorCatchesMutatedGet(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, newTestGame)
	alice := h.Player("alice")

	h.Send(alice, cmdJoin{Name: "Alice"})
	h.Tick()

	// ID 1 was reserved by Init; Alice is ID 2.
	h.Send(alice, cmdAliasBug{ID: 2})
	_, err := h.TickErr()
	require.ErrorIs(t, err, world.ErrAliasedMutation)
}

func TestResetNextIDNeverResetsAndSnapshotRestoresInitPending(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, newTestGame)
	alice := h.Player("alice")

	h.Inject(hostAssign{Note: "persisted-note"})
	h.Send(alice, cmdJoin{Name: "Alice"})
	h.Tick()

	idBefore := h.World().NextID()
	assert.Equal(t, world.ID(2), idBefore)

	// Snapshot & restore mid-run preserves tick, nextID, sync stores, and custom Snapshotter state.
	restored := h.SnapshotAndRestore()
	assert.Equal(t, world.TickNum(1), restored.World().TickNum())
	assert.Equal(t, idBefore, restored.World().NextID())
	assert.Equal(t, 1, restored.Game().restoreCount)
	assert.Equal(t, []string{"persisted-note"}, restored.Game().notes)

	row, ok := restored.Game().Players.Get(2)
	require.True(t, ok)
	assert.Equal(t, "Alice", row.Name)

	// Request reset: OnReset runs, NextID stays monotonic, initPending survives snapshot!
	restored.Send(alice, cmdReset{})
	res := restored.Tick()
	assert.True(t, res.Reset)
	assert.Equal(t, 1, restored.Game().resetCount)
	assert.True(t, restored.World().InitPending())
	assert.Equal(t, 0, restored.Game().Players.Len())
	assert.Equal(t, idBefore, restored.World().NextID())

	// Crash right after reset before Init runs: restore must still have initPending == true.
	afterCrash := restored.SnapshotAndRestore()
	assert.True(t, afterCrash.World().InitPending())

	afterCrash.Tick()
	assert.Equal(t, 1, afterCrash.Game().initCount)
	assert.Equal(t, idBefore+1, afterCrash.World().NextID(), "NextID never resets")
}
