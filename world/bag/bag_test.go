package bag_test

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/bag"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type pos struct{ X, Y float64 }

type hp struct{ Cur int32 }

type (
	spawnCmd   struct{ X, Y float64 }
	destroyCmd struct{ ID world.ID }
)

type bagGame struct {
	Bag       *bag.Bag
	Pos       bag.Table[pos]
	HP        bag.Table[hp]
	Spawn     world.Command[spawnCmd]
	Destroy   world.Command[destroyCmd]
	destroyed []world.ID
}

func newBagGame(reg *world.Registry) *bagGame {
	b := bag.New(reg)
	g := &bagGame{
		Bag:     b,
		Pos:     bag.NewTable[pos](b, "pos"),
		HP:      bag.NewTable[hp](b, "hp"),
		Spawn:   world.NewCommand[spawnCmd](reg, "game.Spawn"),
		Destroy: world.NewCommand[destroyCmd](reg, "game.Destroy"),
	}

	b.OnDestroy(func(id world.ID) {
		g.destroyed = append(g.destroyed, id)
	})

	return g
}

func (g *bagGame) Snapshot(w io.Writer) error { return g.Bag.Encode(w) }
func (g *bagGame) Restore(r io.Reader) error  { return g.Bag.Decode(r) }

func (g *bagGame) Update(ctx *world.Context) {
	for cmd := range g.Spawn.All(ctx) {
		id := g.Bag.Spawn(ctx)
		g.Pos.Set(id, pos{X: cmd.Body.X, Y: cmd.Body.Y})
		g.HP.Set(id, hp{Cur: 100})
	}

	for cmd := range g.Destroy.All(ctx) {
		g.Bag.Destroy(cmd.Body.ID)
	}
}

func TestBagCascadeDestroySnapshotAndMutStability(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, newBagGame)
	p := h.Player("p1")

	h.Send(p, spawnCmd{X: 1, Y: 2})
	h.Send(p, spawnCmd{X: 3, Y: 4})
	h.Send(p, spawnCmd{X: 5, Y: 6})
	h.Tick()

	assert.Equal(t, 3, h.Game().Bag.Len())
	assert.Equal(t, 3, h.Game().Pos.Len())
	assert.Equal(t, 3, h.Game().HP.Len())

	// Destroy entity 2: cascades across Pos & HP and triggers OnDestroy.
	h.Send(p, destroyCmd{ID: 2})
	h.Tick()

	assert.False(t, h.Game().Bag.Alive(2))
	assert.False(t, h.Game().Pos.Has(2))
	assert.False(t, h.Game().HP.Has(2))
	assert.Equal(t, []world.ID{2}, h.Game().destroyed)

	// Writes to destroyed entity are silently ignored.
	h.Game().Pos.Set(2, pos{X: 99, Y: 99})
	assert.False(t, h.Game().Pos.Has(2))

	// Snapshot & restore round-trips alive IDs and all bag tables.
	restored := h.SnapshotAndRestore()
	assert.Equal(t, 2, restored.Game().Bag.Len())
	assert.True(t, restored.Game().Bag.Alive(1))
	assert.False(t, restored.Game().Bag.Alive(2))
	assert.True(t, restored.Game().Bag.Alive(3))

	got, ok := restored.Game().Pos.Get(3)
	require.True(t, ok)
	assert.Equal(t, pos{X: 5, Y: 6}, got)
}
