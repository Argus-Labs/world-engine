// This file is the "Full example" of the Map section of README.md, which shows everything below
// the package clause. TestReadme_FullExamplesAreTheCompiledFiles holds the two together, and
// TestReadme_ThreatExample runs it: change the README and this file as one.

package immutable_test

import (
	"log/slog"
	"maps"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

type Threat struct {
	Table immutable.Map[string, int64]  // damage per player ID
	Bans  immutable.Map[string, uint64] // player ID to the tick the ban ends
}

type Hit struct {
	Attacker string
	Damage   int64
}

type TopThreat struct {
	Player string
	Table  immutable.Map[string, int64]
}

// NewThreat starts every boss ignoring the test accounts for the first 1000 ticks.
func NewThreat() Threat {
	return Threat{Bans: immutable.MapFrom(maps.All(map[string]uint64{"tester-1": 1000, "tester-2": 1000}))} // MapFrom
}

// ApplyHits updates th in place when anything changed and returns a TopThreat snapshot.
func ApplyHits(th *Threat, now uint64, hits []Hit, log *slog.Logger) (TopThreat, bool) {
	// Plain assignment: free copies that the edits below never touch.
	oldTable, oldBans := th.Table, th.Bans

	for _, h := range hits {
		if end, banned := th.Bans.Get(h.Attacker); banned && end > now { // Get
			continue
		}

		if !th.Table.Has(h.Attacker) { // Has
			log.Info("new attacker", slog.String("player", h.Attacker))
		}

		v, _ := th.Table.Get(h.Attacker)     // Get: the zero value when absent
		th.Table.Set(h.Attacker, v+h.Damage) // Set
	}

	th.Table.Delete("")                                                 // Delete: does nothing if absent
	th.Table.DeleteFunc(func(_ string, v int64) bool { return v <= 0 }) // DeleteFunc: healing cancelled it out
	th.Bans.DeleteFunc(func(_ string, end uint64) bool { return end <= now })

	if th.Table.Len() > 100 { // Len
		th.Table.Clear() // Clear: reset a boss the whole server has hit
	}

	sameTable := immutable.MapEqual(th.Table, oldTable)                              // MapEqual
	sameBans := th.Bans.EqualFunc(oldBans, func(a, b uint64) bool { return a == b }) // EqualFunc

	if sameTable && sameBans {
		return TopThreat{}, false
	}

	// All runs in key order, so on a tie the smallest player ID wins, every time.
	top, best := "", int64(0)
	for player, v := range th.Table.All() { // All
		if v > best {
			top, best = player, v
		}
	}

	var total int64
	for v := range th.Table.Values() { // Values
		total += v
	}

	for player := range th.Table.Keys() { // Keys
		log.Debug("on threat table", slog.String("player", player))
	}

	log.Info("threat", slog.String("top", top), slog.Int64("total", total))

	// Later edits to th never change what was returned.
	return TopThreat{Player: top, Table: th.Table}, true
}
