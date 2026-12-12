package golden_test

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// The Rampage combat module: the types of a real game, 56 of them registered. One scenario is a
// short fight, and the other is the load a client's allocation test replays.

func rampageFixture(t *testing.T) fixture {
	t.Helper()

	return newFixture(t, "rampage", combat.WireLock(), combat.WireCodecs(),
		combat.Module(combat.Config{}), combat.ProjectileStub())
}

func rampageScenarios() []scenario {
	return []scenario{
		{name: "rampage", build: rampageFight},
		{name: "rampage-bench", build: rampageBench},
	}
}

// rampageFight is two players and three mobs: a baseline in two parts, movement, hits, a status
// effect that comes and goes, a mob that dies in the tick it is last heard of, and commands.
func rampageFight(t *testing.T) *golden.Script {
	t.Helper()

	f := rampageFixture(t)
	s := f.script()
	ann, bob := ent(1, 1), ent(2, 1)
	rat, bat, ogre := ent(3, 4), ent(4, 1), ent(0x8000_0005, 2)

	s.Comment("Two players and three mobs, in a baseline of two parts, and the game phase.")
	s.Connect()
	s.Recv(f.hello(3, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{
		Tick: 400,
		More: true,
		Tables: f.upserts(
			row{ann, combat.PlayerTag{Owner: "p:ann", Nickname: "Ann"}},
			row{bob, combat.PlayerTag{Owner: "p:bob", Nickname: "Bob", IsBot: true}},
			row{ann, combat.Position{X: 1.5, Y: -2.25}},
			row{bob, combat.Position{X: -8, Y: 3, Altitude: 0.5}},
			row{ann, combat.Health{HP: 90, MaxHP: 100, BaseMaxHP: 100}},
			row{bob, combat.Health{HP: 100, MaxHP: 120, BaseMaxHP: 100}},
			row{ann, combat.Stats{Power: 12, Focus: 3.5, DamageDealtMultiplier: 1}},
			row{bob, combat.Stats{DamageDealtMultiplier: 1}},
		),
		Singletons: f.singletons(combat.GamePhase{TowerMode: true}),
	}))
	s.Recv(f.baseline(&cardinalv2.Baseline{
		Tick: 400,
		Tables: f.upserts(
			row{rat, combat.EnemyTag{Type: "rat"}},
			row{bat, combat.EnemyTag{Type: "bat", IsElite: true}},
			row{ogre, combat.EnemyTag{Type: "ogre", IsBoss: true}},
			row{rat, combat.Position{X: 4, Y: 4}},
			row{bat, combat.Position{X: -3, Y: 9, Altitude: 2}},
			row{ogre, combat.Position{}},
			row{rat, combat.Health{HP: 8, MaxHP: 8, BaseMaxHP: 8}},
			row{bat, combat.Health{HP: 20, MaxHP: 20, BaseMaxHP: 20}},
			row{ogre, combat.Health{HP: 5000, MaxHP: 5000, BaseMaxHP: 5000}},
			row{rat, combat.Velocity{X: -0.5, Y: -0.5}},
			row{bat, combat.Velocity{}},
		),
	}))

	s.Comment("A tick of movement and a hit: a row is replaced, an event names two entities.")
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick: 401,
		Upserts: f.upserts(
			row{rat, combat.Position{X: 3.5, Y: 3.5}},
			row{ann, combat.Health{HP: 84, MaxHP: 100, BaseMaxHP: 100}},
		),
		Events: f.events(
			combat.DamageApplied{Target: ann, Source: rat, Damage: 6, Tag: "melee"},
			combat.HealthUpdate{Entity: ann, Nickname: "Ann", CurrentHP: 84, MaxHP: 100, Change: -6, DisplayChange: -6,
				Reason: "damage", EventID: "401:1"},
		),
	}))

	s.Comment("Two commands. The first is answered in the next frame, with what it did: a status effect")
	s.Comment("on the bat. The second names nobody and is rejected.")
	f.command(s, combat.InflictStatusEffectCommand{
		Target: bat, StatusKind: "burn", DurationSeconds: 2.5, DPS: 4, MovementSpeedFactor: 1, AttackDamageFactor: 1,
		StackBehavior: "refresh",
	})
	f.command(s, combat.AttackPlayerCommand{TargetNickname: "Nobody", Damage: 5})
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick: 402,
		Upserts: f.upserts(
			row{
				bat,
				combat.Buff{
					BuffType:       "burn",
					ModifierAmount: -0.25,
					ExpiresAtTick:  452,
					DurationSec:    2.5,
					Tag:            "status",
					Source:         ann,
					Target:         bat,
				},
			},
			row{bat, combat.BuffList{MovementSpeedModifierSum: -0.25}},
			row{bat, combat.Stunned{UntilTick: 410, EffectID: "402:burn"}},
		),
		Events: f.events(combat.StatusEffectApplied{
			EffectID: "402:burn", Target: bat, StatusKind: "burn", DurationSeconds: 2.5,
		}),
		Replies: []*cardinalv2.Reply{
			reply(1, cardinalv2.ReplyCode_REPLY_CODE_OK, ""),
			reply(2, cardinalv2.ReplyCode_REPLY_CODE_REJECTED, "no player is called Nobody"),
		},
	}))

	s.Comment("Five ticks without a frame, then the rat dies: the events about it arrive while its rows")
	s.Comment("are still there, and then every row of it goes.")
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick: 408,
		Events: f.events(
			combat.DamageApplied{Target: rat, Source: ann, Damage: 31, Tag: "projectile", IsCrit: true},
			combat.EnemyDeath{Enemy: rat, Pos: combat.Position{X: 3.5, Y: 3.5}},
			combat.VFXSpawned{
				VFXID:  "poof",
				Source: ann,
				Target: rat,
				Pos:    combat.Position{X: 3.5, Y: 3.5},
				Tag:    "death",
			},
		),
		Deletes: f.deletes(
			row{
				rat,
				combat.EnemyTag{},
			},
			row{rat, combat.Position{}},
			row{rat, combat.Health{}},
			row{rat, combat.Velocity{}},
			row{bat, combat.Stunned{}},
		),
	}))

	s.Comment("The status effect ends, and the game is paused.")
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:       452,
		Singletons: f.singletons(combat.GamePhase{Paused: true, TowerMode: true}),
		Events:     f.events(combat.StatusEffectRemoved{EffectID: "402:burn", Target: bat}),
		Deletes:    f.deletes(row{bat, combat.Buff{}}, row{bat, combat.BuffList{}}),
	}))

	return s
}

// How much the bench scenario holds. A frame of benchRows changed rows is what a client's
// allocation test replays.
const (
	benchRows  = 300
	benchParts = 3
)

func benchEntity(i int) cardinal.Entity {
	return ent(uint32(i)+1, uint32(i%3)+1)
}

// rampageBench is 300 mobs: a baseline in three parts, then frames that each change 300 rows.
// The first two move every mob, so their rows hold numbers only; the third renames every mob,
// so its rows hold a string each. Its expectations are digests.
func rampageBench(t *testing.T) *golden.Script {
	t.Helper()

	f := rampageFixture(t)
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
				row{e, combat.Health{HP: 100 + i, MaxHP: 400, BaseMaxHP: 400}},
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
