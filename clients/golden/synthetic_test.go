package golden_test

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

func syntheticFixture(t *testing.T) fixture {
	t.Helper()

	return newFixture(t, "synthetic", combat.WireLock(), combat.WireCodecs(),
		combat.Module())
}

func syntheticScenarios() []scenario {
	return []scenario{
		{name: "synthetic", build: syntheticFight},
		{name: "synthetic-bench", build: syntheticBench},
	}
}

// Two baseline parts and four frames exercise lists, scalar updates, events and removal.
func syntheticFight(t *testing.T) *golden.Script {
	t.Helper()
	f := syntheticFixture(t)
	s := f.script()
	a, b := ent(1, 1), ent(2, 1)

	s.Connect()
	s.Recv(f.hello(3, 20))
	s.Recv(
		f.baseline(
			&cardinalv2.Baseline{Tick: 1, More: true, Tables: f.upserts(row{a, combat.PlayerTag{Nickname: "A"}})},
		),
	)
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1, Tables: f.upserts(row{b, combat.Position{X: 1}})}))
	s.Recv(
		f.tick(
			&cardinalv2.TickFrame{Tick: 2, Singletons: f.singletons(combat.Roster{Names: cardinal.ListOf("A", "B")})},
		),
	)
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 3, Upserts: f.upserts(row{b, combat.Position{Y: 2}})}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 4, Events: f.events(combat.Hit{Target: b})}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 5, Deletes: f.deletes(row{b, combat.Position{}})}))

	return s
}

const (
	benchRows  = 300
	benchParts = 3
)

func benchEntity(i int) cardinal.Entity {
	return ent(uint32(i)+1, uint32(i%3)+1)
}

// syntheticBench is 300 mobs: a baseline in three parts, then frames that each change 300 rows.
// The first two move every mob, so their rows hold numbers only; the third renames every mob,
// so its rows hold a string each. Its expectations are digests.
func syntheticBench(t *testing.T) *golden.Script {
	t.Helper()

	f := syntheticFixture(t)
	s := f.script()
	s.Digest = true

	s.Comment("300 mobs with a position, a velocity, a health and a tag each, in a baseline of 3 parts.")
	s.Connect()
	s.Recv(f.hello(3, 20))

	for part := range benchParts {
		var rows []row

		for i := part * benchRows / benchParts; i < (part+1)*benchRows/benchParts; i++ {
			e, x := benchEntity(i), float64(i)
			rows = append(rows,
				row{e, combat.Position{X: x, Y: -x / 2}},
				row{e, combat.Velocity{X: 0.25, Y: -0.125}},
				row{e, combat.Health{HP: 100 + i, MaxHP: 400}},
				row{e, combat.EnemyTag{Type: "mob", IsElite: i%10 == 0}},
			)
		}

		slices := f.upserts(rows...)
		s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1000, More: part < benchParts-1, Tables: slices}))
	}

	for step := 1; step <= 2; step++ {
		s.Comment(fmt.Sprintf("Frame %d: every mob moves. 300 changed rows of numbers.", step))

		rows := make([]row, 0, benchRows)
		for i := range benchRows {
			x := float64(i) + 0.25*float64(step)
			rows = append(rows, row{benchEntity(i), combat.Position{X: x, Y: -x / 2, Altitude: float64(step)}})
		}

		s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 1000 + uint64(step), Upserts: f.upserts(rows...)}))
	}

	s.Comment("Frame 3: every mob gets another tag. 300 changed rows with a string each.")

	rows := make([]row, 0, benchRows)
	for i := range benchRows {
		rows = append(rows, row{benchEntity(i), combat.EnemyTag{Type: fmt.Sprintf("mob-%03d", i), IsElite: i%7 == 0}})
	}

	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 1003, Upserts: f.upserts(rows...)}))

	s.Comment("Frames 4 and 5: every mob loses its velocity, and gets one again. 300 rows removed, 300 added.")

	gone, back := make([]row, 0, benchRows), make([]row, 0, benchRows)
	for i := range benchRows {
		gone = append(gone, row{benchEntity(i), combat.Velocity{}})
		back = append(back, row{benchEntity(i), combat.Velocity{X: float64(i), Y: 1}})
	}

	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 1004, Deletes: f.deletes(gone...)}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 1005, Upserts: f.upserts(back...)}))

	s.Comment("Frame 6: an event of numbers about every mob. 300 events.")

	deaths := make([]any, 0, benchRows)
	for i := range benchRows {
		deaths = append(deaths, combat.EnemyDeath{Enemy: benchEntity(i), Pos: combat.Position{X: float64(i), Y: 2}})
	}

	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 1006, Events: f.events(deaths...)}))

	return s
}
