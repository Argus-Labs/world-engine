package parity_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// TestCriticalStrikeRoll checks the one piece of combat the replay cannot: the critical strike roll.
//
// Both sides seed the roll with the tick and the IDs of the caster, the target and the DoT the
// damage came from (critical_strike.go:40 in Rampage, critTiers in the port). An entity has a
// different number on each side, so in a replay the port rolls with other seeds than Rampage did,
// and TestParity leaves a tick unjudged when a roll came out differently. That is only sound if the
// roll itself is the same function. Here the port's function is given Rampage's own entity IDs as
// entities, for every damage Rampage resolved in the recorded runs, and has to return what Rampage
// recorded: whether it was a critical strike, and of how many tiers.
func TestCriticalStrikeRoll(t *testing.T) {
	// The dungeon run rolls nothing: no hit in it has a chance with a fraction. Every other run must
	// roll, or the test checks nothing for it.
	rollsNothing := map[string]bool{"dungeon": true}

	for _, run := range runs {
		t.Run(run, func(t *testing.T) {
			tr, err := loadTrace(filepath.Join("testdata", run+".jsonl.gz"))
			require.NoError(t, err)

			resolved, rolled, crits := 0, 0, 0

			for i := range tr.ticks {
				tick := &tr.ticks[i]

				for _, hit := range resolvedDamage(tick) {
					resolved++

					chance := hit.applied.get("CriticalStrikeChance").f32()
					if !hit.applied.get("CritEligible").boolean() {
						continue
					}

					if chance != float32(int(chance)) {
						rolled++
					}

					sig := combat.ApplyDamageSignal{
						Caster:    cardinal.Entity(hit.applied.get("SourceEntityID").u64()),
						Target:    cardinal.Entity(hit.applied.get("TargetEntityID").u64()),
						SourceDoT: cardinal.Entity(hit.request.get("SourceDoTEntity").u64()),
						Damage:    hit.applied.get("DamageBeforeCrit").f32(),
						IsDoT:     hit.request.get("IsDoT").boolean(),
						IsHealing: hit.request.get("IsHealing").boolean(),
						Crit: combat.CritConfig{
							Chance:         chance,
							Multiplier:     hit.applied.get("CriticalStrikeDamageMultiplier").f32(),
							DotsCanCrit:    hit.request.get("DoTsCanCrit").boolean(),
							HealingCanCrit: hit.request.get("HealingCanCrit").boolean(),
						},
					}

					got := combat.ResolveCriticalStrike(cardinal.TickNum(tick.T), sig)
					want := hit.applied.get("IsCrit").boolean()

					if want {
						crits++
					}

					assert.Equal(t, want, got.IsCrit,
						"tick %d: damage from #%d to #%d at chance %v", tick.T, sig.Caster, sig.Target, chance)
					assert.Equal(t, hit.applied.get("CritTiers").integer(), got.Tiers,
						"tick %d: damage from #%d to #%d at chance %v", tick.T, sig.Caster, sig.Target, chance)
				}
			}

			t.Logf("%s: %d damages resolved, %d of them rolled (a chance with a fraction), %d critical strikes",
				run, resolved, rolled, crits)

			if rollsNothing[run] {
				assert.Zero(t, rolled, "the run rolls a critical strike now: take it off the list")
			} else {
				assert.Positive(t, rolled, "the run rolls no critical strike: the test checks nothing")
			}
		})
	}
}

// resolved is one damage Rampage resolved: the request its damage system took, and what it reported.
type resolved struct {
	request rv
	applied rv
}

// resolvedDamage pairs each damage a tick's damage system reported with the request it came from.
// The system takes the tick's requests in order and reports each it does not drop, so the reports
// are the requests in order with gaps: each report goes with the next request for the same target
// from the same source.
func resolvedDamage(tick *traceTick) []resolved {
	var requests, reports []rv

	for _, seg := range tick.Seg {
		for _, se := range seg.Se {
			switch name, _ := se[0].(string); name {
			case "apply_damage_system_event":
				requests = append(requests, raw(se[len(se)-1], name))
			case "damage_applied_system_event":
				reports = append(reports, raw(se[len(se)-1], name))
			}
		}
	}

	var out []resolved

	next := 0

	for _, report := range reports {
		for ; next < len(requests); next++ {
			req := requests[next]
			if req.get("CasterEntity").u32() == report.get("SourceEntityID").u32() &&
				req.get("TargetEntity").u32() == report.get("TargetEntityID").u32() {
				out = append(out, resolved{request: req, applied: report})
				next++

				break
			}
		}
	}

	return out
}
