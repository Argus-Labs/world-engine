package arena

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// Tally keeps the scoreboard from combat's death signals, and ends a run that has lasted its
// ticks: it requests a reset, which takes every entity when the tick commits. The next tick
// starts with Kickoff.
type Tally struct {
	RunTicks int

	Deaths     cardinal.Recv[combat.EnemyDeathSignal]
	BossDeaths cardinal.Recv[combat.BossDeathSignal]
	Wave       cardinal.WriteSingleton[Wave]
	Roster     cardinal.WriteSingleton[Roster]
	Over       cardinal.Emit[RunOver]
	Reset      cardinal.Reset
}

// Run implements the system.
func (s Tally) Run(t cardinal.Tick) {
	if slain := s.Deaths.Len() + s.BossDeaths.Len(); slain > 0 {
		wave := s.Wave.Mut()
		wave.Slain += uint64(slain)

		if bosses := s.BossDeaths.Len(); bosses > 0 {
			wave.BossAlive = false
			wave.BossDueAt = t.Number + bossRespawn
			wave.BossSlain += uint32(bosses) //nolint:gosec // G115: a count
		}
	}

	wave := s.Wave.Get()
	if s.RunTicks <= 0 || t.Number-wave.StartedAt < cardinal.TickNum(s.RunTicks) {
		return
	}

	s.Roster.Mut().Runs++
	s.Over.Send(RunOver{Run: wave.Run, Slain: wave.Slain})
	s.Reset.Request()
}

// Medic looks after the heroes: one that has been down for reviveAfter ticks is put back on its
// feet at full health, and one that is hurt gets a little back every regenEvery ticks. The second
// goes through combat's queue of health intents, which combat drained earlier in the tick: the
// intent waits in the queue, across the tick boundary, for the next tick.
type Medic struct {
	Heroes  cardinal.Read[Hero]
	Downed  cardinal.Write[combat.DownedState]
	Health  cardinal.Write[combat.Health]
	Mend    cardinal.Push[combat.HealthIntent]
	Revived cardinal.Emit[HeroRevived]
}

// Run implements the system.
func (s Medic) Run(t cardinal.Tick) {
	for hero, state := range s.Heroes.All() {
		hp, ok := s.Health.Get(hero)
		if !ok {
			continue
		}

		if down, isDown := s.Downed.Get(hero); isDown && down.IsDowned {
			if t.Number < down.DownedAtTick+reviveAfter {
				continue
			}

			// It keeps the count of how often it has gone down: combat reads it for the next
			// bleedout.
			s.Downed.Set(hero, combat.DownedState{ConsecutiveDownedCount: down.ConsecutiveDownedCount})
			s.Health.Mut(hero).HP = hp.MaxHP
			s.Revived.Send(HeroRevived{Hero: hero, HP: hp.MaxHP})

			continue
		}

		// The heroes take turns, by seat.
		if hp.HP < hp.MaxHP && (t.Number+cardinal.TickNum(state.Seat))%regenEvery == 0 {
			s.Mend.Push(combat.HealthIntent{Player: hero, DeltaHP: regenHP})
		}
	}
}
