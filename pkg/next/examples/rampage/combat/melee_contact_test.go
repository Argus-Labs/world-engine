package combat_test

// The melee system: Rampage's shards/gameplay/internal/melee/internal/systems/system.go and
// pattern.go, and the hook it raises for a hit, EmitMeleeHit in
// internal/abilities/systems/manual_melee.go. Rampage's own tests of the system need its move
// catalog and its physics plugin; these pin the same rules on the port's signal.
//
// The numbers of the two recorded swings are those of the parity run "dungeon": the contact, the
// history before it, the enemies physics returned, the two physics queries Rampage made and the
// history it left, at ticks 154, 155 and 212. The port must ask the same queries bit for bit, which
// is what the parity oracle answers by.

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// physicsQuery is one query the melee system made: its kind and its four numbers.
type physicsQuery struct {
	kind string
	args [4]float64
}

func overlapQuery(minX, minZ, maxX, maxZ float64) physicsQuery {
	return physicsQuery{kind: "OverlapAABB", args: [4]float64{minX, minZ, maxX, maxZ}}
}

func sightQuery(ax, az, bx, bz float64) physicsQuery {
	return physicsQuery{kind: "WallBlocksLOS", args: [4]float64{ax, az, bx, bz}}
}

// scriptedPhysics is a PhysicsQuery that answers every overlap with the entities it was told to
// find, says a wall hides the places it was told are walled, and keeps every query in the order it
// was asked. Its answers depend on nothing but what the test set: the test world runs every tick on
// two shards and compares them, and both ask this one stub.
type scriptedPhysics struct {
	found  []cardinal.Entity
	walled map[combat.Vec2]bool // by the line's far end
	asked  []physicsQuery
}

func (p *scriptedPhysics) OverlapAABB(minX, minZ, maxX, maxZ float64) []cardinal.Entity {
	p.asked = append(p.asked, overlapQuery(minX, minZ, maxX, maxZ))

	return slices.Clone(p.found)
}

func (p *scriptedPhysics) WallBlocksLOS(ax, az, bx, bz float64) bool {
	p.asked = append(p.asked, sightQuery(ax, az, bx, bz))

	return p.walled[combat.Vec2{X: bx, Y: bz}]
}

// requireQueries fails unless the system asked exactly these queries, in this order, with the same
// bits in every number. Each of the test world's shards asks them, so the stub has heard the whole
// sequence once per shard.
func requireQueries(t *testing.T, p *scriptedPhysics, want ...physicsQuery) {
	t.Helper()

	if len(want) == 0 {
		require.Empty(t, p.asked)

		return
	}

	require.Zero(t, len(p.asked)%len(want), "queries asked: %+v", p.asked)
	require.NotEmpty(t, p.asked)

	for i, asked := range p.asked {
		q := want[i%len(want)]
		require.Equal(t, q.kind, asked.kind, "query %d", i)

		for j := range q.args {
			require.Equal(t, math.Float64bits(q.args[j]), math.Float64bits(asked.args[j]),
				"query %d (%s), number %d: asked %v, want %v", i, q.kind, j, asked.args[j], q.args[j])
		}
	}
}

// newDungeon starts a world whose match is a Combat Dungeon, with scripted physics.
func newDungeon(t *testing.T) (*cardinaltest.World, *scriptedPhysics) {
	t.Helper()

	phys := &scriptedPhysics{walled: map[combat.Vec2]bool{}}
	w := newCombatWorld(t, combat.Config{Physics: phys})
	cardinaltest.SetSingleton(w, combat.GamePhase{ManualCombat: true})

	return w, phys
}

// spawnMob spawns an enemy with a body of the given radius.
func spawnMob(w *cardinaltest.World, hp int, radius float64, pos combat.Position) cardinal.Entity {
	return w.Spawn("world",
		combat.EnemyTag{Type: "mob"},
		combat.EnemyStats{PierceValue: 1, BodyRadius: radius},
		combat.Health{HP: hp, MaxHP: hp, BaseMaxHP: hp},
		pos,
	)
}

// swordKit and spearKit are a manual weapon's move as the melee system sees it: an ability with one
// hook that fires on a hit.
func swordKit() combat.AbilityKit {
	return combat.AbilityKit{
		AbilityID:  "manual_sword",
		OnMeleeHit: cardinal.ListOf(combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 12}),
	}
}

func spearKit() combat.AbilityKit {
	return combat.AbilityKit{
		AbilityID: "manual_spear_jab",
		OnMeleeHit: cardinal.ListOf(combat.HookSpec{
			Kind: combat.HookApplyDamage, Damage: 9, SourceAbilityID: "manual_spear",
		}),
	}
}

// swing sends one contact and runs the melee system alone for a tick.
func swing(w *cardinaltest.World, c combat.MeleeContactSignal) []combat.HookContext {
	cardinaltest.SendSignal(w, c)
	cardinaltest.RunSystem[combat.MeleeContactSystem](w)

	return ranHooks(w)
}

// The spear's jab of the run "dungeon", ticks 154 and 155: a thrust of reach 2 and radius 0.15
// whose tip moves a quarter of the reach in each contact. The box asked of physics is the box round
// the tip's path, widened by the tip's radius (system.go:194), and the path starts where the last
// contact's tip ended (pattern.go:28). The first contact finds nobody; the second reaches a mob of
// radius 0.75, asks for a wall on the line to it (system.go:145) and hits it.
func TestMeleeThrustSweepsTheTipsPath(t *testing.T) {
	t.Parallel()

	const (
		originX, originZ = -12.700891609549775, 20.788314851791274
		mobX, mobZ       = -14.037715760260998, 20.583591320012328
	)

	w, phys := newDungeon(t)
	bob := spawnPlayer(w, w.Player("bob"), "Bob", 100)
	mob := spawnMob(w, 50, 0.75, combat.Position{X: mobX, Y: mobZ, Altitude: 1.5})

	jab := combat.MeleeContactSignal{
		Owner: bob, Sequence: 3, Index: 0, Kit: spearKit(),
		Origin:    combat.Position{X: originX, Y: originZ},
		Direction: combat.Vec2{X: -0.9884761142249254, Y: -0.15137691900283887},
		Pattern:   combat.MeleePatternThrust, Reach: 2, Radius: 0.15,
		SourceKind: combat.SourceKindDirect,
	}

	// The swing opened a tick before, with its tip at the player.
	cardinaltest.Set(w, bob, combat.MeleeHistory{
		Sequence: 3, Index: 0, HasTip: true, Tip: combat.Vec2{X: originX, Y: originZ},
	})

	// Tick 154: the tip goes from the player to a quarter of the reach.
	first := jab
	first.From, first.To = 0, 0.2500000000000001
	require.Empty(t, swing(w, first))
	requireQueries(t, phys,
		overlapQuery(-13.345129666662238, 20.562626392289854, -12.550891609549774, 20.938314851791272))

	hist := mustGet[combat.MeleeHistory](t, w, bob)
	require.True(t, hist.HasTip)
	require.Equal(t, combat.Vec2{X: -13.195129666662238, Y: 20.712626392289856}, hist.Tip)
	require.Zero(t, hist.Targets.Len())

	// Tick 155: from a quarter to a half, starting at the tip the last contact left.
	second := jab
	second.From, second.To = 0.2500000000000001, 0.5000000000000001
	phys.asked, phys.found = nil, []cardinal.Entity{mob}

	hooks := swing(w, second)

	requireQueries(t, phys,
		overlapQuery(-13.8393677237747, 20.486937932788436, -13.045129666662238, 20.862626392289854),
		sightQuery(originX, originZ, mobX, mobZ))

	require.Len(t, hooks, 1)
	hit := hooks[0]
	assert.Equal(t, bob, hit.Caster)
	assert.Equal(t, mob, hit.Target)
	assert.Equal(t, combat.TriggerOnMeleeHit, hit.Trigger)
	assert.Equal(t, combat.EntityTypeEnemy, hit.EntityType)
	assert.Equal(t, combat.Position{X: originX, Y: originZ}, hit.CasterPos)
	// A hit carries its move's delivery kind, a direct hit for a jab (manual_melee.go:101), and the
	// enemy's place on the ground narrowed to float32, with no altitude (manual_melee.go:97).
	assert.Equal(t, combat.SourceKindDirect, hit.SourceKind)
	assert.Equal(t, combat.TargetPoint{X: float32(mobX), Y: float32(mobZ)}, hit.TargetPos)
	assert.True(t, sameSpec(spearKit().OnMeleeHit.At(0), hit.Spec))

	hist = mustGet[combat.MeleeHistory](t, w, bob)
	require.Equal(t, []cardinal.Entity{mob}, slices.Collect(hist.Targets.Values()))
	require.Equal(t, combat.Vec2{X: -13.6893677237747, Y: 20.636937932788435}, hist.Tip)
}

// The sword's swing of the run "dungeon", tick 212: an arc of reach 4 and 110 degrees. Physics is
// asked for the square of the reach (system.go:193) and returns two mobs. One is inside the sector
// and is hit, after the wall query. The other is 3.13 from the player, inside the reach, and 69
// degrees off the swing, outside the sector and not near enough to its edge: the shape does not
// touch it (pattern.go:40), so no wall query is made for it and it is not hit.
func TestMeleeArcHitsInsideItsSectorOnly(t *testing.T) {
	t.Parallel()

	const (
		originX, originZ = -13.98518736423997, 17.12151739778535
		nearX, nearZ     = -14.332948953216109, 16.023746820748336
		sideX, sideZ     = -11.530789228160305, 15.174379392061685
	)

	w, phys := newDungeon(t)
	alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
	near := spawnMob(w, 364, 0.85, combat.Position{X: nearX, Y: nearZ})
	side := spawnMob(w, 2, 0.75, combat.Position{X: sideX, Y: sideZ})

	// Physics returns the two in any order, and one of them twice: the system takes them in entity
	// order, each once.
	phys.found = []cardinal.Entity{side, near, side}

	hooks := swing(w, combat.MeleeContactSignal{
		Owner: alice, Sequence: 7, Index: 0, Kit: swordKit(),
		Origin:    combat.Position{X: originX, Y: originZ},
		Direction: combat.Vec2{X: -0.3019976526449705, Y: -0.9533086686886508},
		Pattern:   combat.MeleePatternArc, Reach: 4, ArcDegrees: 110,
		From: 0, To: 0.4500000000000002,
		SourceKind: combat.SourceKindArc,
	})

	requireQueries(t, phys,
		overlapQuery(-17.98518736423997, 13.12151739778535, -9.98518736423997, 21.12151739778535),
		sightQuery(originX, originZ, nearX, nearZ))

	require.Len(t, hooks, 1)
	assert.Equal(t, near, hooks[0].Target)
	assert.Equal(t, combat.SourceKindArc, hooks[0].SourceKind, "a sword's hit is an arc (manual_melee.go:101)")
	assert.Equal(t, combat.TargetPoint{X: float32(nearX), Y: float32(nearZ)}, hooks[0].TargetPos)

	hist := mustGet[combat.MeleeHistory](t, w, alice)
	assert.Equal(t, []cardinal.Entity{near}, slices.Collect(hist.Targets.Values()))
	assert.False(t, hist.HasTip, "an arc leaves no tip (system.go:166)")
}

// An arc reaches a target inside its sector out to the reach plus the target's radius, and outside
// the sector a target whose circle crosses one of the sector's two edges (pattern.go:41 to :55).
func TestMeleeArcReachesToItsEdges(t *testing.T) {
	t.Parallel()

	// A quarter circle of reach 5 about +X: the edges are the rays at 45 degrees, and each ends at
	// (3.54, 3.54) from the player. A point at (2, 2.5) is 51 degrees off, outside, and 0.354 from
	// the nearer edge. A point at (3.6, 4) is 48 degrees off and 0.469 from the edge's far end.
	for name, tc := range map[string]struct {
		pos    combat.Position
		radius float64
		hit    bool
	}{
		"ahead, within reach":                {pos: combat.Position{X: 3}, radius: 0.5, hit: true},
		"ahead, its body reaching in":        {pos: combat.Position{X: 5.4}, radius: 0.5, hit: true},
		"ahead, beyond reach and body":       {pos: combat.Position{X: 5.6}, radius: 0.5, hit: false},
		"on the edge":                        {pos: combat.Position{X: 2, Y: 2}, radius: 0.1, hit: true},
		"off the edge, its body crossing it": {pos: combat.Position{X: 2, Y: 2.5}, radius: 0.5, hit: true},
		"off the other edge, the same":       {pos: combat.Position{X: 2, Y: -2.5}, radius: 0.5, hit: true},
		"off the edge, its body short of it": {pos: combat.Position{X: 2, Y: 2.5}, radius: 0.3, hit: false},
		"behind, its body over the player":   {pos: combat.Position{X: -0.3}, radius: 0.5, hit: true},
		"behind, clear of the player":        {pos: combat.Position{X: -1}, radius: 0.5, hit: false},
		"off the edge's far end, body on it": {pos: combat.Position{X: 3.6, Y: 4}, radius: 0.5, hit: true},
		"off the edge's far end, body short": {pos: combat.Position{X: 3.6, Y: 4}, radius: 0.4, hit: false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w, phys := newDungeon(t)
			alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
			mob := spawnMob(w, 50, tc.radius, tc.pos)
			phys.found = []cardinal.Entity{mob}

			hooks := swing(w, combat.MeleeContactSignal{
				Owner: alice, Sequence: 1, Kit: swordKit(), Direction: combat.Vec2{X: 1},
				Pattern: combat.MeleePatternArc, Reach: 5, ArcDegrees: 90,
			})

			if tc.hit {
				require.Len(t, hooks, 1)
				require.Equal(t, mob, hooks[0].Target)
			} else {
				require.Empty(t, hooks)
			}
		})
	}
}

// A thrust reaches a target whose circle comes within the tip's radius of the tip's path, the
// path's two ends included (pattern.go:56 to :67). With no tip left by an earlier contact the path
// starts at From along the direction (pattern.go:27).
func TestMeleeThrustReachesAlongItsPath(t *testing.T) {
	t.Parallel()

	// The tip of radius 0.25 goes from 1 to 3 along +X.
	for name, tc := range map[string]struct {
		pos combat.Position
		hit bool
	}{
		"on the path":                     {pos: combat.Position{X: 2}, hit: true},
		"beside the path, within reach":   {pos: combat.Position{X: 2, Y: 0.7}, hit: true},
		"beside the path, out of reach":   {pos: combat.Position{X: 2, Y: 0.8}, hit: false},
		"before the path's start, near":   {pos: combat.Position{X: 0.3}, hit: true},
		"before the path's start, far":    {pos: combat.Position{X: 0.2}, hit: false},
		"past the path's end, near":       {pos: combat.Position{X: 3.7}, hit: true},
		"past the path's end, far":        {pos: combat.Position{X: 3.8}, hit: false},
		"at the player, behind the start": {pos: combat.Position{}, hit: false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w, phys := newDungeon(t)
			bob := spawnPlayer(w, w.Player("bob"), "Bob", 100)
			mob := spawnMob(w, 50, 0.5, tc.pos)
			phys.found = []cardinal.Entity{mob}

			hooks := swing(w, combat.MeleeContactSignal{
				Owner: bob, Sequence: 1, Kit: spearKit(), Direction: combat.Vec2{X: 1},
				Pattern: combat.MeleePatternThrust, Reach: 4, Radius: 0.25, From: 0.25, To: 0.75,
			})

			// The box is the path's, widened by the tip's radius, whatever it holds.
			require.Equal(t, overlapQuery(0.75, -0.25, 3.25, 0.25), phys.asked[0])

			if tc.hit {
				require.Len(t, hooks, 1)
			} else {
				require.Empty(t, hooks)
			}

			hist := mustGet[combat.MeleeHistory](t, w, bob)
			require.True(t, hist.HasTip)
			require.Equal(t, combat.Vec2{X: 3}, hist.Tip, "the tip ends at To along the direction (system.go:168)")
		})
	}
}

// A thrust's contact starts where the swing's last contact left the tip, in the world, not at From
// along the direction from where the player stands now: a player who moves during the jab sweeps
// the ground between the two (pattern.go:28). Here the player steps aside between two contacts, and
// a mob that stands between the old tip and the new end is hit; the path from From would pass it.
func TestMeleeThrustSweepsOnFromItsLastTip(t *testing.T) {
	t.Parallel()

	w, phys := newDungeon(t)
	bob := spawnPlayer(w, w.Player("bob"), "Bob", 100)
	mob := spawnMob(w, 50, 0.1, combat.Position{X: 3, Y: 0.75})
	phys.found = []cardinal.Entity{mob}

	jab := combat.MeleeContactSignal{
		Owner: bob, Sequence: 1, Kit: spearKit(), Direction: combat.Vec2{X: 1},
		Pattern: combat.MeleePatternThrust, Reach: 4, Radius: 0.25, From: 0.25, To: 0.5,
	}

	// From the player at the origin the tip goes from 1 to 2 along +X, and is nowhere near the mob.
	require.Empty(t, swing(w, jab))
	require.Equal(t, combat.Vec2{X: 2}, mustGet[combat.MeleeHistory](t, w, bob).Tip)

	// The player is now at (1, 1.5). The tip goes on from (2, 0) to three quarters of the reach
	// ahead of him, (4, 1.5), and the mob is on the way.
	phys.asked = nil
	next := jab
	next.Origin = combat.Position{X: 1, Y: 1.5}
	next.From, next.To = 0.5, 0.75

	hooks := swing(w, next)

	requireQueries(t, phys, overlapQuery(1.75, -0.25, 4.25, 1.75), sightQuery(1, 1.5, 3, 0.75))
	require.Len(t, hooks, 1)
	require.Equal(t, mob, hooks[0].Target)
	require.Equal(t, combat.Vec2{X: 4, Y: 1.5}, mustGet[combat.MeleeHistory](t, w, bob).Tip)
}

// A swing hits a target once. A contact of the same swing leaves out what the swing already hit,
// before it asks physics for a wall; a contact of another swing starts the history again, the
// thrust's tip with it (prepareContact, system.go:107, and seenTarget, system.go:134).
func TestMeleeSwingHitsATargetOnce(t *testing.T) {
	t.Parallel()

	w, phys := newDungeon(t)
	bob := spawnPlayer(w, w.Player("bob"), "Bob", 100)
	mob := spawnMob(w, 50, 0.5, combat.Position{X: 2})

	jab := combat.MeleeContactSignal{
		Owner: bob, Sequence: 1, Kit: spearKit(), Direction: combat.Vec2{X: 1},
		Pattern: combat.MeleePatternThrust, Reach: 4, Radius: 0.25, From: 0.25, To: 0.5,
	}

	phys.found = []cardinal.Entity{mob}

	require.Len(t, swing(w, jab), 1)

	// The same swing's next contact: the mob is still in the box and is not hit again.
	phys.asked = nil
	next := jab
	next.From, next.To = 0.5, 0.75

	require.Empty(t, swing(w, next))
	requireQueries(t, phys, overlapQuery(1.75, -0.25, 3.25, 0.25))

	hist := mustGet[combat.MeleeHistory](t, w, bob)
	require.Equal(t, 1, hist.Targets.Len())
	require.Equal(t, combat.Vec2{X: 3}, hist.Tip)

	// Another swing: the history is its own, and its path starts at From, not at the old tip.
	phys.asked = nil
	again := jab
	again.Sequence = 2

	require.Len(t, swing(w, again), 1)
	requireQueries(t, phys, overlapQuery(0.75, -0.25, 2.25, 0.25), sightQuery(0, 0, 2, 0))

	hist = mustGet[combat.MeleeHistory](t, w, bob)
	require.Equal(t, uint32(2), hist.Sequence)
	require.Equal(t, []cardinal.Entity{mob}, slices.Collect(hist.Targets.Values()))
	require.Equal(t, combat.Vec2{X: 2}, hist.Tip)
}

// A candidate is hit only if it is a living enemy the shape touches with no wall between. The wall
// is asked for last, and only about a candidate that passed the rest (system.go:133 to :154).
func TestMeleeLeavesOutWhatItCannotHit(t *testing.T) {
	t.Parallel()

	w, phys := newDungeon(t)
	alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
	friend := spawnPlayer(w, w.Player("carol"), "Carol", 100)
	cardinaltest.Set(w, friend, combat.Position{X: 1})

	dead := spawnMob(w, 0, 0.5, combat.Position{X: 1.5})
	hidden := spawnMob(w, 50, 0.5, combat.Position{X: 2})
	open := spawnMob(w, 50, 0.5, combat.Position{X: 2.5})

	phys.walled[combat.Vec2{X: 2}] = true
	phys.found = []cardinal.Entity{friend, dead, hidden, open}

	hooks := swing(w, combat.MeleeContactSignal{
		Owner: alice, Sequence: 1, Kit: swordKit(), Direction: combat.Vec2{X: 1},
		Pattern: combat.MeleePatternArc, Reach: 5, ArcDegrees: 90,
	})

	requireQueries(t, phys, overlapQuery(-5, -5, 5, 5), sightQuery(0, 0, 2, 0), sightQuery(0, 0, 2.5, 0))

	require.Len(t, hooks, 1)
	require.Equal(t, open, hooks[0].Target)

	hist := mustGet[combat.MeleeHistory](t, w, alice)
	require.Equal(t, []cardinal.Entity{open}, slices.Collect(hist.Targets.Values()),
		"a target behind a wall is not in the history: a later contact may reach it")
}

// Melee belongs to manual combat. Outside a Combat Dungeon the system resolves nothing
// (system.go:27); in one, a contact whose owner is not a player, or whose swing is bound to no
// ability, resolves nothing and leaves the history as it was (system.go:37 and :60); and a move
// whose pattern is neither an arc nor a thrust touches nothing (pattern.go:70).
func TestMeleeContactsThatResolveNothing(t *testing.T) {
	t.Parallel()

	contact := func(owner cardinal.Entity) combat.MeleeContactSignal {
		return combat.MeleeContactSignal{
			Owner: owner, Sequence: 4, Kit: swordKit(), Direction: combat.Vec2{X: 1},
			Pattern: combat.MeleePatternArc, Reach: 5, ArcDegrees: 90,
		}
	}
	before := combat.MeleeHistory{Sequence: 3, Index: 1}

	t.Run("outside a Combat Dungeon", func(t *testing.T) {
		t.Parallel()

		w, phys := newDungeon(t)
		cardinaltest.SetSingleton(w, combat.GamePhase{})

		alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
		mob := spawnMob(w, 50, 0.5, combat.Position{X: 2})
		phys.found = []cardinal.Entity{mob}

		cardinaltest.Set(w, alice, before)

		require.Empty(t, swing(w, contact(alice)))
		requireQueries(t, phys)
		require.Equal(t, uint32(3), mustGet[combat.MeleeHistory](t, w, alice).Sequence)
	})

	t.Run("an owner that is not a player", func(t *testing.T) {
		t.Parallel()

		w, phys := newDungeon(t)
		owner := spawnMob(w, 50, 0.5, combat.Position{})
		mob := spawnMob(w, 50, 0.5, combat.Position{X: 2})
		phys.found = []cardinal.Entity{mob}

		require.Empty(t, swing(w, contact(owner)))
		requireQueries(t, phys)
		require.False(t, cardinaltest.Has[combat.MeleeHistory](w, owner))
	})

	t.Run("a swing bound to no ability", func(t *testing.T) {
		t.Parallel()

		w, phys := newDungeon(t)
		alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
		mob := spawnMob(w, 50, 0.5, combat.Position{X: 2})
		phys.found = []cardinal.Entity{mob}

		cardinaltest.Set(w, alice, before)

		unbound := contact(alice)
		unbound.Kit = combat.AbilityKit{}

		require.Empty(t, swing(w, unbound))
		requireQueries(t, phys)

		hist := mustGet[combat.MeleeHistory](t, w, alice)
		require.Equal(t, uint32(3), hist.Sequence)
		require.Equal(t, uint32(1), hist.Index)
	})

	t.Run("a pattern that is no shape", func(t *testing.T) {
		t.Parallel()

		w, phys := newDungeon(t)
		alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
		mob := spawnMob(w, 50, 0.5, combat.Position{X: 2})
		phys.found = []cardinal.Entity{mob}

		shapeless := contact(alice)
		shapeless.Pattern = ""

		require.Empty(t, swing(w, shapeless))
		requireQueries(t, phys, overlapQuery(-5, -5, 5, 5))
		require.Equal(t, uint32(4), mustGet[combat.MeleeHistory](t, w, alice).Sequence)
	})
}

// A sword's hit, through the whole tick: the hit is an arc, so the player's arc wildcard scales it
// (internal/player/components/wildcards.go:162), and the match is a Combat Dungeon, so the damage
// is doubled first (damage_processing.go:50). 12 doubled is 24, and 24 by 1.5 is 36.
func TestMeleeHitTakesTheArcWildcard(t *testing.T) {
	t.Parallel()

	w, phys := newDungeon(t)
	alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
	cardinaltest.Set(w, alice, combat.PlayerWildcards{ArcDamageMultiplier: 1.5, ProjectileDamageMultiplier: 3})

	mob := spawnMob(w, 100, 0.5, combat.Position{X: 2})
	phys.found = []cardinal.Entity{mob}

	cardinaltest.SendSignal(w, combat.MeleeContactSignal{
		Owner: alice, Sequence: 1, Kit: swordKit(), Direction: combat.Vec2{X: 1},
		Pattern: combat.MeleePatternArc, Reach: 5, ArcDegrees: 90, SourceKind: combat.SourceKindArc,
	})
	w.Tick()

	require.Equal(t, 100-36, mustGet[combat.Health](t, w, mob).HP)

	// The same swing as a direct hit, the kind of a spear's jab: no wildcard is scoped to it.
	jabbed := spawnMob(w, 100, 0.5, combat.Position{X: 2})
	phys.found = []cardinal.Entity{jabbed}

	cardinaltest.SendSignal(w, combat.MeleeContactSignal{
		Owner: alice, Sequence: 2, Kit: swordKit(), Direction: combat.Vec2{X: 1},
		Pattern: combat.MeleePatternArc, Reach: 5, ArcDegrees: 90, SourceKind: combat.SourceKindDirect,
	})
	w.Tick()

	require.Equal(t, 100-24, mustGet[combat.Health](t, w, jabbed).HP)
}
