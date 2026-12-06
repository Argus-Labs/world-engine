package arena

import (
	"math"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// Seating is what it takes to give an identity a hero. Kickoff and Lobby both seat heroes, and
// each holds one.
type Seating struct {
	Seats int
	Kit   combat.AbilityKit

	Entities  cardinal.Entities
	Heroes    cardinal.Write[Hero]
	Intents   cardinal.Write[Intent]
	Headings  cardinal.Write[Heading]
	Tags      cardinal.Write[combat.PlayerTag]
	Health    cardinal.Write[combat.Health]
	Positions cardinal.Write[combat.Position]
	Velocity  cardinal.Write[combat.Velocity]
	Metrics   cardinal.Write[combat.Metric]
	Stats     cardinal.Write[combat.Stats]
	Wildcards cardinal.Write[combat.PlayerWildcards]
	Melee     cardinal.Write[combat.MeleeHistory]
	Abilities cardinal.Write[combat.AbilityInstance]
	Runtimes  cardinal.Write[combat.AbilityRuntime]
	Welcomes  cardinal.Emit[Welcome]
}

// heroOf returns the hero an identity owns, or zero when it has none.
func heroOf(entities cardinal.Entities, heroes cardinal.Read[Hero], id cardinal.Identity) cardinal.Entity {
	for e := range entities.OwnedBy(id) {
		if heroes.Has(e) {
			return e
		}
	}

	return 0
}

// seat gives id a hero, unless it has one or every seat is taken, and returns the hero it has.
func (s Seating) seat(id cardinal.Identity) cardinal.Entity {
	if hero := heroOf(s.Entities, s.Heroes.Read, id); !hero.IsZero() {
		return hero
	}

	seat := s.Heroes.Len()
	if seat >= s.Seats {
		return 0
	}

	// A player's nickname is the name it signed in with, which no other identity has.
	nickname, _ := id.Player()

	// The heroes stand on a ring about the origin, a seat apart.
	sin, cos := detmath.Sincos(float64(seat) * (2 * math.Pi / float64(s.Seats)))

	hero := s.Entities.Spawn(id)

	s.Heroes.Set(hero, Hero{Seat: uint32(seat)}) //nolint:gosec // G115: below MaxSeats
	s.Intents.Set(hero, Intent{})
	s.Headings.Set(hero, Heading{})
	s.Tags.Set(hero, combat.PlayerTag{Owner: id, Nickname: nickname, Level: 1})
	s.Health.Set(hero, combat.Health{HP: heroHP, MaxHP: heroHP, BaseMaxHP: heroHP})
	s.Positions.Set(hero, combat.Position{X: heroRing * cos, Y: heroRing * sin})
	s.Velocity.Set(hero, combat.Velocity{})
	s.Metrics.Set(hero, combat.Metric{})
	s.Stats.Set(hero, combat.Stats{
		Power: 120, OffensivePotency: 110, SupportivePotency: 100, DamageDealtMultiplier: 1,
	})
	s.Wildcards.Set(hero, combat.PlayerWildcards{
		DamageMultiplier: 1.15, ProjectileDamageMultiplier: 1.1, CritDamageBonus: 0.25,
	})
	s.Melee.Set(hero, combat.MeleeHistory{})

	// Its abilities are its children: they have its owner and go when it goes.
	for slot := range 2 {
		ability := s.Entities.SpawnChild(hero)

		s.Abilities.Set(ability, combat.AbilityInstance{Owner: hero, Kit: s.Kit, NumberOfCasts: 1})
		s.Runtimes.Set(ability, combat.AbilityRuntime{
			OwnerEntity: hero, IsAutoCast: slot == 0, CooldownRemaining: 3, CooldownStarted: true,
		})
	}

	s.Welcomes.Send(Welcome{Identity: id, Hero: hero, Seat: uint32(seat)}) //nolint:gosec // G115: below MaxSeats

	return hero
}

// Kickoff starts a run: it sets combat's switches, seeds the spawner and opens the scoreboard.
// The heroes of the identities that are connected are seated by the Lobby, in the same tick: an
// Init system cannot send the events that seating a hero sends.
type Kickoff struct {
	Seed          uint64
	DebugCommands bool

	Roster   cardinal.ReadSingleton[Roster]
	Flags    cardinal.WriteSingleton[combat.DebugFlags]
	Phase    cardinal.WriteSingleton[combat.GamePhase]
	Wave     cardinal.WriteSingleton[Wave]
	Director cardinal.WriteSingleton[Director]
}

// Run implements the Init system.
func (s Kickoff) Run(t cardinal.Tick) {
	roster := s.Roster.Get()

	s.Flags.Set(combat.DebugFlags{EnableDebugCommands: s.DebugCommands})
	// Melee swings resolve only in a Combat Dungeon.
	s.Phase.Set(combat.GamePhase{ManualCombat: true})

	// Every run draws its own numbers.
	rng := cardinal.NewRNG(s.Seed, uint64(roster.Runs))

	s.Director.Set(Director{Hi: rng.Hi, Lo: rng.Lo})
	s.Wave.Set(Wave{Run: roster.Runs + 1, StartedAt: t.Number})
}

// Lobby follows the sessions: it keeps the roster of who is connected, seats a hero for an
// identity that has none, and marks the hero of one that left as away. In the first tick of a
// run it seats everybody who is connected: on the shard's first run that is nobody, and after a
// reset it is whoever stayed.
type Lobby struct {
	Seating Seating

	Started      cardinal.Recv[transport.Started]
	Connected    cardinal.Recv[transport.Connected]
	Disconnected cardinal.Recv[transport.Disconnected]
	Roster       cardinal.WriteSingleton[Roster]
	Wave         cardinal.WriteSingleton[Wave]
}

// Run implements the system.
func (s Lobby) Run(cardinal.Tick) {
	if !s.Wave.Get().Seated {
		for id := range s.Roster.Get().Present.Values() {
			s.Seating.seat(id)
		}

		s.Wave.Mut().Seated = true
	}

	if s.Started.Len() == 0 && s.Connected.Len() == 0 && s.Disconnected.Len() == 0 {
		return
	}

	// A start of the host process: no session survived it, and nobody was told that they ended.
	if s.Started.Len() > 0 {
		for id := range s.Roster.Get().Present.Values() {
			s.leave(id)
		}

		s.Roster.Mut().Present = cardinal.List[cardinal.Identity]{}
	}

	// An identity's sessions come and go in turn, so of the signals about one identity in one
	// tick only the balance matters: more arrivals than departures and it is here, fewer and it
	// is gone, as many and it is where it was. The two streams do not say which came first.
	for left := range s.Disconnected.All() {
		if s.balance(left.Identity) < 0 && s.unlist(left.Identity) {
			s.leave(left.Identity)
		}
	}

	for joined := range s.Connected.All() {
		if s.balance(joined.Identity) > 0 && s.list(joined.Identity) {
			s.join(joined.Identity)
		}
	}
}

// balance returns how many more sessions of id opened than ended this tick.
func (s Lobby) balance(id cardinal.Identity) int {
	n := 0

	for joined := range s.Connected.All() {
		if joined.Identity == id {
			n++
		}
	}

	for left := range s.Disconnected.All() {
		if left.Identity == id {
			n--
		}
	}

	return n
}

// list puts id on the roster and reports whether it was not on it.
func (s Lobby) list(id cardinal.Identity) bool {
	if s.Roster.Get().Present.ContainsFunc(func(have cardinal.Identity) bool { return have == id }) {
		return false
	}

	s.Roster.Mut().Present.Append(id)

	return true
}

// unlist takes id off the roster and reports whether it was on it.
func (s Lobby) unlist(id cardinal.Identity) bool {
	at := s.Roster.Get().Present.IndexFunc(func(have cardinal.Identity) bool { return have == id })
	if at < 0 {
		return false
	}

	s.Roster.Mut().Present.Delete(at, at+1)

	return true
}

// join seats id's hero, or has the hero it left come back.
func (s Lobby) join(id cardinal.Identity) {
	hero := s.Seating.seat(id)
	if hero.IsZero() {
		return
	}

	if intent := s.Seating.Intents.Mut(hero); intent != nil {
		intent.Away = false
	}
}

// leave marks id's hero as away. The hero keeps its seat: its player may come back.
func (s Lobby) leave(id cardinal.Identity) {
	hero := heroOf(s.Seating.Entities, s.Seating.Heroes.Read, id)
	if hero.IsZero() {
		return
	}

	s.Seating.Intents.Set(hero, Intent{Away: true})
}
