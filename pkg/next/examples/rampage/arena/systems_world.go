package arena

import (
	"math"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// Spawner keeps the arena full: while fewer than Mobs mobs are alive it spawns some on the rim,
// and when the boss is due it puts one in the middle. Where a mob appears and what kind it is
// come from the Director's random numbers, which are state.
type Spawner struct {
	Mobs       int
	PerTick    int
	HalfExtent float64

	Director  cardinal.WriteSingleton[Director]
	Wave      cardinal.WriteSingleton[Wave]
	Entities  cardinal.Entities
	Minds     cardinal.Write[Mob]
	Headings  cardinal.Write[Heading]
	Enemies   cardinal.Write[combat.EnemyTag]
	Stats     cardinal.Write[combat.EnemyStats]
	Bosses    cardinal.Write[combat.BossMetadata]
	Health    cardinal.Write[combat.Health]
	Positions cardinal.Write[combat.Position]
}

// Run implements the system.
func (s Spawner) Run(t cardinal.Tick) {
	wave := s.Wave.Get()

	alive := s.Minds.Len()
	if wave.BossAlive {
		alive--
	}

	spawns := min(s.Mobs-alive, s.PerTick)
	bossDue := !wave.BossAlive && t.Number >= wave.BossDueAt

	if spawns <= 0 && !bossDue {
		return
	}

	scored := s.Wave.Mut()

	if spawns > 0 {
		director := s.Director.Mut()
		rng := cardinal.RNG{Hi: director.Hi, Lo: director.Lo}

		for range spawns {
			kind := kindFodder()

			switch roll := rng.IntN(mobKindOdds); {
			case roll < eliteOdds:
				kind = kindElite()
			case roll < eliteOdds+exploderOdds:
				kind = kindExploder()
			}

			sin, cos := detmath.Sincos(rng.Float64() * (2 * math.Pi))
			s.spawn(kind, combat.Position{X: s.HalfExtent * cos, Y: s.HalfExtent * sin})
		}

		director.Hi, director.Lo = rng.Hi, rng.Lo
		scored.Spawned += uint64(spawns)
	}

	if bossDue {
		kind := kindBoss()
		boss := s.spawn(kind, combat.Position{})

		s.Enemies.Set(boss, combat.EnemyTag{Type: kind.name, IsBoss: true})
		s.Bosses.Set(boss, combat.BossMetadata{BossID: kind.name, DefenseMultiplier: 2, Featured: true})

		scored.BossAlive = true
		scored.Spawned++
	}
}

// spawn makes one mob of a kind at a place. A mob has no owner.
func (s Spawner) spawn(kind mobKind, at combat.Position) cardinal.Entity {
	e := s.Entities.Spawn("")

	s.Enemies.Set(e, combat.EnemyTag{Type: kind.name, IsElite: kind.elite})
	s.Stats.Set(e, combat.EnemyStats{ContactDamage: kind.contactDamage, PierceValue: 1, BodyRadius: kind.radius})
	s.Health.Set(e, combat.Health{HP: kind.hp, MaxHP: kind.hp, BaseMaxHP: kind.hp})
	s.Positions.Set(e, at)
	s.Minds.Set(e, Mob{Speed: kind.speed, Reach: heroRadius + kind.radius})
	s.Headings.Set(e, Heading{})

	return e
}

// heroAt is a hero a mob can walk at, and where it stands.
type heroAt struct {
	entity cardinal.Entity
	x, y   float64
}

// Steer moves everything: the heroes where their players pointed them, and each mob a step toward
// the hero it is after, slower when it is chilled or sliced and not at all when it is stunned.
type Steer struct {
	HalfExtent float64

	Heroes    cardinal.Read[Hero]
	Intents   cardinal.Read[Intent]
	Downed    cardinal.Read[combat.DownedState]
	Minds     cardinal.Write[Mob]
	Headings  cardinal.Write[Heading]
	Positions cardinal.Write[combat.Position]
	Velocity  cardinal.Write[combat.Velocity]
	Stunned   cardinal.Read[combat.Stunned]
	BuffLists cardinal.Read[combat.BuffList]
	Stacks    cardinal.Read[combat.StackState]
}

// Run implements the system.
func (s Steer) Run(t cardinal.Tick) {
	// The heroes a mob can walk at: the ones on their feet whose players are here. The array is
	// on the stack; a run seats at most MaxSeats.
	var (
		buf    [MaxSeats]heroAt
		heroes = buf[:0]
	)

	for hero := range s.Heroes.All() {
		if at, ok := s.walk(hero); ok && len(heroes) < len(buf) {
			heroes = append(heroes, at)
		}
	}

	if len(heroes) == 0 {
		return
	}

	for e, mind := range s.Minds.All() {
		s.chase(t.Number, e, mind, heroes)
	}
}

// walk moves one hero a step along its intent and reports where it stands, and whether a mob can
// walk at it.
func (s Steer) walk(hero cardinal.Entity) (heroAt, bool) {
	pos := s.Positions.Mut(hero)
	if pos == nil {
		return heroAt{}, false
	}

	intent, _ := s.Intents.Get(hero)
	down, _ := s.Downed.Get(hero)

	x, y := intent.X, intent.Y
	if down.IsDowned || intent.Away {
		x, y = 0, 0
	}

	// A product is rounded before it meets a sum: a fused multiply-add would give other last bits
	// on the machines that have one.
	pos.X = clamp(pos.X+float64(x*heroStep), s.HalfExtent)
	pos.Y = clamp(pos.Y+float64(y*heroStep), s.HalfExtent)

	if v := s.Velocity.Mut(hero); v != nil {
		*v = combat.Velocity{X: x * heroStep, Y: y * heroStep}
	}

	// A hero's turn is sent in the tick it turns, whatever the table's interval.
	if x != 0 || y != 0 {
		length := detmath.Hypot(x, y)
		turned := Heading{X: float32(x / length), Y: float32(y / length)}

		if h := s.Headings.Mut(hero); h != nil && *h != turned {
			*h = turned

			s.Headings.Urgent(hero)
		}
	}

	return heroAt{entity: hero, x: pos.X, y: pos.Y}, !down.IsDowned && !intent.Away
}

// chase moves one mob a step toward its hero. Now and then, and whenever its hero is gone, it
// picks the nearest one again; the mobs take turns at that, by entity index.
func (s Steer) chase(tick cardinal.TickNum, e cardinal.Entity, mind Mob, heroes []heroAt) {
	if s.Stunned.Has(e) {
		return
	}

	pos := s.Positions.Mut(e)
	if pos == nil {
		return
	}

	target, found := heroAt{}, false

	if (uint64(tick)+uint64(e.Index()))%retargetEvery != 0 {
		for i := range heroes {
			if heroes[i].entity == mind.Target {
				target, found = heroes[i], true

				break
			}
		}
	}

	if !found {
		target = nearest(heroes, pos.X, pos.Y)

		if target.entity != mind.Target {
			s.Minds.Mut(e).Target = target.entity
		}
	}

	dx, dy := target.x-pos.X, target.y-pos.Y

	distance := detmath.Hypot(dx, dy)
	if distance <= mind.Reach {
		return
	}

	speed := mind.Speed
	if buffs, ok := s.BuffLists.Get(e); ok {
		speed *= buffs.MovementSpeedMultiplier()
	}

	if stacks, ok := s.Stacks.Get(e); ok {
		speed *= stacks.SlowMultiplier(tick)
	}

	// It stops when it touches, and does not step past.
	step := math.Min(speed, distance-mind.Reach)
	ux, uy := dx/distance, dy/distance

	pos.X += float64(ux * step)
	pos.Y += float64(uy * step)

	if h := s.Headings.Mut(e); h != nil {
		*h = Heading{X: float32(ux), Y: float32(uy)}
	}
}

// nearest returns the hero nearest to a point. Of two as near, it is the one seated first.
func nearest(heroes []heroAt, x, y float64) heroAt {
	best, bestDistance := heroes[0], math.Inf(1)

	for i := range heroes {
		dx, dy := heroes[i].x-x, heroes[i].y-y

		if d := float64(dx*dx) + float64(dy*dy); d < bestDistance {
			best, bestDistance = heroes[i], d
		}
	}

	return best
}

func clamp(v, limit float64) float64 {
	return math.Max(-limit, math.Min(limit, v))
}

// BroadPhase is the arena's physics step, as far as combat needs one: it fills the Field with
// where the enemies stand now, for the queries of this tick's swings, and writes the contacts
// between heroes and the mobs touching them, which combat turns into contact damage.
type BroadPhase struct {
	Field *Field

	Heroes    cardinal.Read[Hero]
	Positions cardinal.Read[combat.Position]
	Enemies   cardinal.Read[combat.EnemyTag]
	Stats     cardinal.Read[combat.EnemyStats]
	Contacts  cardinal.WriteSingleton[combat.ActiveContacts]
}

// Run implements the system.
func (s BroadPhase) Run(cardinal.Tick) {
	f := s.Field
	f.reset()

	for e := range s.Enemies.All() {
		pos, ok := s.Positions.Get(e)
		if !ok {
			continue
		}

		radius := defaultBodyRadius
		if stats, has := s.Stats.Get(e); has && stats.BodyRadius > 0 {
			radius = stats.BodyRadius
		}

		f.add(e, pos.X, pos.Y, radius)
	}

	f.seal()

	pairs := f.pairs[:0]

	for hero := range s.Heroes.All() {
		if pos, ok := s.Positions.Get(hero); ok {
			pairs = f.touching(pairs, hero, pos.X, pos.Y)
		}
	}

	f.pairs = pairs

	// The singleton is written only when the contacts changed: a list is built from the pairs,
	// and most ticks the same mobs touch the same heroes.
	current := s.Contacts.Get().Pairs

	same := current.Len() == len(pairs)
	for i := 0; same && i < len(pairs); i++ {
		same = current.At(i) == pairs[i]
	}

	if !same {
		s.Contacts.Set(combat.ActiveContacts{Pairs: cardinal.ListOf(pairs...)})
	}
}
