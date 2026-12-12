package arena

import (
	"math"

	"github.com/argus-labs/world-engine/pkg/examples/rampage/combat"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/detmath"
)

// What a command is rejected with. Clients read these.
const (
	RejectNoHero       = "no hero: every seat of the run is taken"
	RejectDown         = "the hero is down"
	RejectBadDirection = "the direction is not a number"
	RejectNoDirection  = "a swing needs a direction"
	RejectCooldown     = "not ready yet"
	RejectNoSlot       = "the ability has no such hook"
	RejectNoTarget     = "the target is not a living enemy"
	RejectOutOfRange   = "the target is out of range"
	RejectNoSight      = "a wall hides the target"
	RejectNoChaos      = "this arena was built without chaos"
)

// Actor is how a command system finds the hero of the command's sender and learns whether it can
// act.
type Actor struct {
	Entities world.Entities
	Heroes   world.Write[Hero]
	Downed   world.Read[combat.DownedState]
}

// hero returns the sender's hero, or the rejection of a sender that has none.
func (a Actor) hero(sender world.Identity) (world.Entity, error) {
	hero := heroOf(a.Entities, a.Heroes.Read, sender)
	if hero.IsZero() {
		return 0, world.Reject(RejectNoHero)
	}

	return hero, nil
}

// standing returns the sender's hero, or the rejection of a sender whose hero cannot act.
func (a Actor) standing(sender world.Identity) (world.Entity, error) {
	hero, err := a.hero(sender)
	if err != nil {
		return 0, err
	}

	if down, ok := a.Downed.Get(hero); ok && down.IsDowned {
		return 0, world.Reject(RejectDown)
	}

	return hero, nil
}

// unit returns the vector (x, y) shortened to length one if it is longer, its length, and
// whether both parts are numbers.
func unit(x, y float64) (float64, float64, float64, bool) {
	if math.IsNaN(x) || math.IsNaN(y) || math.IsInf(x, 0) || math.IsInf(y, 0) {
		return 0, 0, 0, false
	}

	length := detmath.Hypot(x, y)
	if length > 1 {
		return x / length, y / length, 1, true
	}

	return x, y, length, true
}

// MoveSystem takes the Move commands: each sets where its sender's hero is headed.
type MoveSystem struct {
	Cmds    world.Cmds[Move]
	Actor   Actor
	Intents world.Write[Intent]
}

// Run implements the system.
func (s MoveSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[Move]) error {
		hero, err := s.Actor.hero(c.Sender)
		if err != nil {
			return err
		}

		x, y, _, ok := unit(c.Body.X, c.Body.Y)
		if !ok {
			return world.Reject(RejectBadDirection)
		}

		// A hero that is down takes the order and walks when it is up again.
		s.Intents.Set(hero, Intent{X: x, Y: y})

		return nil
	})
}

// CastSystem takes the Cast commands: each raises one hook of the hero's ability on its target,
// which combat's hook executor then gates, scales and dispatches like a hook from a projectile.
type CastSystem struct {
	Kit   combat.AbilityKit
	Field *Field

	Cmds      world.Cmds[Cast]
	Actor     Actor
	Positions world.Read[combat.Position]
	Enemies   world.Read[combat.EnemyTag]
	Health    world.Read[combat.Health]
	Hooks     world.Send[combat.ExecuteHookSignal]
}

// Run implements the system.
func (s CastSystem) Run(t world.Tick) {
	s.Cmds.Each(func(c world.Cmd[Cast]) error {
		hero, err := s.Actor.standing(c.Sender)
		if err != nil {
			return err
		}

		if int(c.Body.Slot) >= s.Kit.OnCast.Len() {
			return world.Reject(RejectNoSlot)
		}

		state := s.Actor.Heroes.Mut(hero)
		if t.Number < state.CastReadyAt {
			return world.Reject(RejectCooldown)
		}

		target := c.Body.Target

		tag, isEnemy := s.Enemies.Get(target)
		if hp, ok := s.Health.Get(target); !isEnemy || !ok || hp.HP <= 0 {
			return world.Reject(RejectNoTarget)
		}

		from, _ := s.Positions.Get(hero)
		to, _ := s.Positions.Get(target)

		if detmath.Hypot(to.X-from.X, to.Y-from.Y) > castRange {
			return world.Reject(RejectOutOfRange)
		}

		if s.Field.WallBlocksLOS(from.X, from.Y, to.X, to.Y) {
			return world.Reject(RejectNoSight)
		}

		state.CastReadyAt = t.Number + castCooldown
		state.Casts++

		entityType := combat.EntityTypeEnemy
		if tag.IsBoss {
			entityType = combat.EntityTypeBoss
		}

		s.Hooks.Send(combat.ExecuteHookSignal{Context: combat.HookContext{
			Caster:     hero,
			Target:     target,
			CasterPos:  from,
			TargetPos:  combat.TargetPointOf(to),
			AbilityID:  s.Kit.AbilityID,
			Kit:        s.Kit,
			HasKit:     true,
			Spec:       s.Kit.OnCast.At(int(c.Body.Slot)),
			EntityType: entityType,
			SourceKind: combat.SourceKindProjectile,
		}})

		return nil
	})
}

// SwingSystem takes the Swing commands: each is one contact of a melee swing, which combat's
// melee system resolves against the Field into hits.
type SwingSystem struct {
	Kit combat.AbilityKit

	Cmds      world.Cmds[Swing]
	Actor     Actor
	Positions world.Read[combat.Position]
	Contacts  world.Send[combat.MeleeContactSignal]
}

// Run implements the system.
func (s SwingSystem) Run(t world.Tick) {
	s.Cmds.Each(func(c world.Cmd[Swing]) error {
		hero, err := s.Actor.standing(c.Sender)
		if err != nil {
			return err
		}

		x, y, length, ok := unit(c.Body.X, c.Body.Y)
		if !ok {
			return world.Reject(RejectBadDirection)
		}

		if length == 0 {
			return world.Reject(RejectNoDirection)
		}

		state := s.Actor.Heroes.Mut(hero)
		if t.Number < state.SwingReadyAt {
			return world.Reject(RejectCooldown)
		}

		state.SwingReadyAt = t.Number + swingCooldown
		state.Swings++

		origin, _ := s.Positions.Get(hero)

		contact := combat.MeleeContactSignal{
			Owner:     hero,
			Sequence:  state.Swings,
			Origin:    origin,
			Kit:       s.Kit,
			Direction: combat.Vec2{X: x / length, Y: y / length},
		}

		if c.Body.Thrust {
			contact.Pattern, contact.SourceKind = combat.MeleePatternThrust, combat.SourceKindDirect
			contact.Reach, contact.Radius, contact.To = thrustReach, thrustRadius, 1
		} else {
			contact.Pattern, contact.SourceKind = combat.MeleePatternArc, combat.SourceKindArc
			contact.Reach, contact.ArcDegrees = swingReach, swingArcDegrees
		}

		s.Contacts.Send(contact)

		return nil
	})
}

// TripSystem takes the Trip commands. In an arena built with Config.Chaos one panics, as a bug
// in a system would: the tick aborts, and the host runs it again without its commands.
type TripSystem struct {
	Chaos bool

	Cmds world.Cmds[Trip]
}

// Run implements the system.
func (s TripSystem) Run(world.Tick) {
	s.Cmds.Each(func(world.Cmd[Trip]) error {
		if !s.Chaos {
			return world.Reject(RejectNoChaos)
		}

		panic("arena: tripped")
	})
}
