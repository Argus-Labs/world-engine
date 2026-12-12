package combat

import (
	"math"
	"slices"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
)

// defaultEnemyBodyRadius is the radius of an enemy whose body has none of its own (Rampage's
// EnemyCollisionRadius, system/collision_radius.go:12).
const defaultEnemyBodyRadius = 0.5

// MeleeContactSystem resolves the contacts of manual melee swings into hits. For each contact it
// asks physics for the enemies near the move's shape, keeps those the shape touches that no wall
// hides and the swing has not hit before, and raises the ability's OnMeleeHit hooks on each
// (Rampage's melee system, internal/melee/internal/systems/system.go).
//
// The physics queries are made in Rampage's order: one overlap for the contact, then one line of
// sight for each candidate the shape touches, the candidates in entity order.
type MeleeContactSystem struct {
	Physics PhysicsQuery

	Phase      cardinal.ReadSingleton[GamePhase]
	Contacts   cardinal.Recv[MeleeContactSignal]
	Players    cardinal.Read[PlayerTag]
	Enemies    cardinal.Read[EnemyTag]
	Health     cardinal.Read[Health]
	Positions  cardinal.Read[Position]
	EnemyStats cardinal.Read[EnemyStats]
	Histories  cardinal.Write[MeleeHistory]
	HooksOut   cardinal.Send[ExecuteHookSignal]
}

// Run resolves the tick's contacts in the order they were sent. Melee belongs to manual combat:
// outside a Combat Dungeon no contact is resolved (system.go:27).
func (s MeleeContactSystem) Run(cardinal.Tick) {
	if s.Physics == nil || !s.Phase.Get().ManualCombat {
		return
	}

	for c := range s.Contacts.All() {
		s.resolveSwing(c)
	}
}

// resolveSwing resolves one contact of a swing and records what it did in the owner's history.
func (s MeleeContactSystem) resolveSwing(c MeleeContactSignal) {
	// A contact whose owner is not a player, or whose swing is bound to no ability, resolves
	// nothing and leaves the history as it is (system.go:37 and :60).
	if !s.Players.Has(c.Owner) || c.Kit.AbilityID == "" {
		return
	}

	// The history belongs to one swing. A contact of the same swing adds to it; a contact of
	// another starts it again (prepareContact, system.go:107).
	hist, _ := s.Histories.Get(c.Owner)
	if hist.Sequence != c.Sequence || hist.Index != c.Index {
		hist = MeleeHistory{Sequence: c.Sequence, Index: c.Index}
	}

	sweep := meleeSweepFor(c, hist)

	for _, enemy := range s.candidates(sweep, c.Origin) {
		pos, ok := s.touchedTargetPos(c, sweep, hist, enemy)
		if !ok {
			continue
		}

		hist.Targets.Append(enemy)
		s.emitMeleeHits(c, enemy, pos)
	}

	// A thrust remembers where its tip ended, so that the swing's next contact sweeps on from
	// there even when the player has moved in between (system.go:166).
	if c.Pattern == MeleePatternThrust {
		hist.HasTip = true
		hist.Tip = Vec2{X: c.Origin.X + sweep.bx, Y: c.Origin.Y + sweep.bz}
	}

	s.Histories.Set(c.Owner, hist)
}

// candidates asks physics for the enemies in the box round the sweep, and returns them in entity
// order, each once. The box is the square of the reach about the origin, or for a thrust the box
// round the tip's path widened by the tip's radius (system.go:192).
func (s MeleeContactSystem) candidates(g meleeSweep, origin Position) []cardinal.Entity {
	minX, minZ, maxX, maxZ := -g.reach, -g.reach, g.reach, g.reach
	if g.pattern == MeleePatternThrust {
		minX, minZ = math.Min(g.ax, g.bx)-g.radius, math.Min(g.az, g.bz)-g.radius
		maxX, maxZ = math.Max(g.ax, g.bx)+g.radius, math.Max(g.az, g.bz)+g.radius
	}

	found := s.Physics.OverlapAABB(origin.X+minX, origin.Y+minZ, origin.X+maxX, origin.Y+maxZ)
	slices.Sort(found)

	return slices.Compact(found)
}

// touchedTargetPos reports whether the contact hits candidate enemy, and where the enemy stands.
// It hits a living enemy that the swing has not hit yet, that the move's shape touches, and that
// no wall hides from the swing's origin. Physics is asked for the wall last, and only about an
// enemy that passed the rest (system.go:133).
func (s MeleeContactSystem) touchedTargetPos(
	c MeleeContactSignal,
	sweep meleeSweep,
	hist MeleeHistory,
	enemy cardinal.Entity,
) (Position, bool) {
	if !s.Enemies.Has(enemy) {
		return Position{}, false
	}

	hp, ok := s.Health.Get(enemy)
	if !ok || hp.HP <= 0 {
		return Position{}, false
	}

	if hist.Targets.ContainsFunc(func(e cardinal.Entity) bool { return e == enemy }) {
		return Position{}, false
	}

	pos, _ := s.Positions.Get(enemy)
	radius := defaultEnemyBodyRadius

	if st, hasStats := s.EnemyStats.Get(enemy); hasStats && st.BodyRadius > 0 {
		radius = st.BodyRadius
	}

	if !sweep.touches(pos.X-c.Origin.X, pos.Y-c.Origin.Y, radius) {
		return Position{}, false
	}

	if s.Physics.WallBlocksLOS(c.Origin.X, c.Origin.Y, pos.X, pos.Y) {
		return Position{}, false
	}

	return pos, true
}

// emitMeleeHits raises the ability's OnMeleeHit hooks for one confirmed hit. The hooks carry the
// move's delivery kind, the swing's origin as the caster's place and the enemy's place on the
// ground, narrowed to float32 and with no altitude (Rampage's EmitMeleeHit,
// internal/abilities/systems/manual_melee.go:83).
func (s MeleeContactSystem) emitMeleeHits(c MeleeContactSignal, enemy cardinal.Entity, pos Position) {
	for hook := range c.Kit.OnMeleeHit.Values() {
		s.HooksOut.Send(ExecuteHookSignal{
			Context: HookContext{
				Caster:     c.Owner,
				Target:     enemy,
				CasterPos:  Position{X: c.Origin.X, Y: c.Origin.Y},
				TargetPos:  TargetPoint{X: float32(pos.X), Y: float32(pos.Y)},
				AbilityID:  c.Kit.AbilityID,
				Kit:        c.Kit,
				HasKit:     true,
				Spec:       hook,
				Trigger:    TriggerOnMeleeHit,
				EntityType: EntityTypeEnemy,
				SourceKind: c.SourceKind,
			},
		})
	}
}

// meleeSweep is the area one contact of a swing covers, in coordinates relative to the contact's
// origin (Rampage's geometry, internal/melee/internal/systems/pattern.go:11).
//
// The arithmetic on it is Rampage's, operation for operation, with every product rounded before it
// meets a sum: a fused multiply-add would give other last bits on the targets that have one, and
// the answer to "does the shape touch" must not depend on the machine.
type meleeSweep struct {
	pattern        string
	reach, radius  float64
	dx, dz         float64 // the swing's direction
	ax, az, bx, bz float64 // a thrust: the two ends of the tip's path
	arcSin, arcCos float64 // an arc: sine and cosine of half the sector's angle
}

// meleeSweepFor builds the sweep of contact c. A thrust's tip travels from From to To along the
// direction, both fractions of the reach. When the swing's last contact left a tip, this one starts
// from where that tip stood instead (pattern.go:18).
func meleeSweepFor(c MeleeContactSignal, hist MeleeHistory) meleeSweep {
	g := meleeSweep{pattern: c.Pattern, reach: c.Reach, radius: c.Radius, dx: c.Direction.X, dz: c.Direction.Y}

	switch c.Pattern {
	case MeleePatternArc:
		const fullTurnDegrees = 360

		g.arcSin, g.arcCos = detmath.Sincos(c.ArcDegrees * math.Pi / fullTurnDegrees)
	case MeleePatternThrust:
		g.ax, g.az = c.Reach*c.From*g.dx, c.Reach*c.From*g.dz
		if hist.HasTip {
			g.ax, g.az = hist.Tip.X-c.Origin.X, hist.Tip.Y-c.Origin.Y
		}

		g.bx, g.bz = c.Reach*c.To*g.dx, c.Reach*c.To*g.dz
	}

	return g
}

// touches reports whether the sweep reaches a circle of targetRadius at (x, z), relative to the
// contact's origin (pattern.go:37).
//
// An arc reaches a target within the reach that is inside the sector, or whose circle crosses one
// of the sector's two edges. A thrust reaches a target whose circle comes within the tip's radius
// of the tip's path. Any other pattern reaches nothing.
func (g meleeSweep) touches(x, z, targetRadius float64) bool {
	switch g.pattern {
	case MeleePatternArc:
		distance := detmath.Hypot(x, z)
		if distance > g.reach+targetRadius {
			return false
		}

		forward := float64(x*g.dx) + float64(z*g.dz)
		if forward >= distance*g.arcCos {
			return true
		}

		// Outside the sector, the nearest point of it lies on the nearer edge, the ends of the
		// edge at the player and at full reach included.
		side := math.Abs(float64(x*g.dz) - float64(z*g.dx))
		along := math.Max(0, math.Min(g.reach, float64(forward*g.arcCos)+float64(side*g.arcSin)))

		return detmath.Hypot(forward-float64(along*g.arcCos), side-float64(along*g.arcSin)) <= targetRadius
	case MeleePatternThrust:
		vx, vz := g.bx-g.ax, g.bz-g.az

		t := 0.0
		if length2 := float64(vx*vx) + float64(vz*vz); length2 > 0 {
			t = math.Max(0, math.Min(1, (float64((x-g.ax)*vx)+float64((z-g.az)*vz))/length2))
		}

		dx, dz := x-(g.ax+float64(t*vx)), z-(g.az+float64(t*vz))
		radius := g.radius + targetRadius

		return float64(dx*dx)+float64(dz*dz) <= float64(radius*radius)
	}

	return false
}
