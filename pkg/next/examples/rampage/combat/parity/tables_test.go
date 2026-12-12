package parity_test

import (
	"reflect"
	"slices"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// derivedComponent is the component the recorder writes for the facts combat reads that no Rampage
// component holds: whether the game is paused, in tower mode, and the process's debug flags.
const derivedComponent = "~derived"

// bossComponent is the component the recorder writes on a boss for what Rampage's swarm director
// says of it: whether its death would be the round's featured encounter.
const bossComponent = "~boss"

// bodyComponent is the component the recorder writes on an enemy for the one fact combat reads
// from its physics body: the radius of its first shape.
const bodyComponent = "~body"

// portTable is one of the port's component tables with everything the oracle does to it: make the
// row Rampage's components stand for, and read, write and delete rows inside a tick (through a
// feeder's handles) and between ticks (through the test world).
type portTable struct {
	name string
	// deps are the Rampage components the row is made from. A segment that touches none of them
	// cannot have changed the row.
	deps []string

	project func(o *oracle, m *modelEnt) (any, bool)

	read   func(h *handles, e cardinal.Entity) (any, bool)
	write  func(h *handles, e cardinal.Entity, v any)
	remove func(h *handles, e cardinal.Entity)

	rows func(w *cardinaltest.World) ([]cardinal.Entity, map[cardinal.Entity]any)
	set  func(w *cardinaltest.World, e cardinal.Entity, v any)
	del  func(w *cardinaltest.World, e cardinal.Entity)
}

// tableOf describes the table of T. absent, when given, says which values of T stand for no row:
// Rampage keeps some components on an entity for its whole life and empties them where the port
// deletes the row, and the two are the same state.
func tableOf[T any](
	pick func(*handles) cardinal.Write[T],
	row func(*oracle, *modelEnt) (T, bool),
	absent func(T) bool,
	deps ...string,
) portTable {
	name := reflect.TypeFor[T]().Name()

	return portTable{
		name: name,
		deps: deps,
		project: func(o *oracle, m *modelEnt) (any, bool) {
			v, ok := row(o, m)

			return v, ok
		},
		read: func(h *handles, e cardinal.Entity) (any, bool) {
			v, ok := pick(h).Get(e)
			if ok && absent != nil && absent(v) {
				return v, false
			}

			return v, ok
		},
		write:  func(h *handles, e cardinal.Entity, v any) { pick(h).Set(e, v.(T)) },
		remove: func(h *handles, e cardinal.Entity) { pick(h).Delete(e) },
		rows: func(w *cardinaltest.World) ([]cardinal.Entity, map[cardinal.Entity]any) {
			view, ok := w.Shard().View().TableByName("combat." + name)
			if !ok {
				panic("the port has no table " + name)
			}

			ents := slices.Clone(view.Entities())
			out := make(map[cardinal.Entity]any, len(ents))

			for _, e := range ents {
				v, _ := cardinaltest.Get[T](w, e)
				if absent != nil && absent(v) {
					continue
				}

				out[e] = v
			}

			return ents, out
		},
		set: func(w *cardinaltest.World, e cardinal.Entity, v any) { cardinaltest.Set(w, e, v.(T)) },
		del: func(w *cardinaltest.World, e cardinal.Entity) { cardinaltest.Delete[T](w, e) },
	}
}

func isZero[T comparable](v T) bool {
	var zero T

	return v == zero
}

func noStacks(s combat.StackState) bool { return s.Entries.Len() == 0 }

// portTables are the port's 29 component tables, in the order its manifest declares them.
var portTables = []portTable{
	tableOf(func(h *handles) cardinal.Write[combat.Position] { return h.Position },
		rowPosition, nil, "transform_2d", "altitude"),
	tableOf(func(h *handles) cardinal.Write[combat.Velocity] { return h.Velocity },
		rowVelocity, nil, "velocity_2d"),
	tableOf(func(h *handles) cardinal.Write[combat.PlayerTag] { return h.PlayerTag },
		rowPlayerTag, nil, "playertag", "bot_tag", "level"),
	tableOf(func(h *handles) cardinal.Write[combat.DashState] { return h.DashState },
		rowDashState, nil, "dash_state"),
	tableOf(func(h *handles) cardinal.Write[combat.LevelUpMode] { return h.LevelUpMode },
		rowLevelUpMode, nil, "level_up_mode"),
	tableOf(func(h *handles) cardinal.Write[combat.PetShield] { return h.PetShield },
		rowPetShield, nil, "visual_pet_state"),
	tableOf(func(h *handles) cardinal.Write[combat.PlayerWildcards] { return h.PlayerWildcards },
		rowPlayerWildcards, nil, "player_wildcards"),
	tableOf(func(h *handles) cardinal.Write[combat.DownedState] { return h.DownedState },
		rowDownedState, nil, "downed_state"),
	tableOf(func(h *handles) cardinal.Write[combat.LastHit] { return h.LastHit },
		rowLastHit, isZero[combat.LastHit], "last_hit"),
	tableOf(func(h *handles) cardinal.Write[combat.Metric] { return h.Metric },
		rowMetric, nil, "combat_metric"),
	tableOf(func(h *handles) cardinal.Write[combat.EnemyTag] { return h.EnemyTag },
		rowEnemyTag, nil, "enemytag"),
	tableOf(func(h *handles) cardinal.Write[combat.EnemyStats] { return h.EnemyStats },
		rowEnemyStats, nil, "enemy_stats", bodyComponent),
	tableOf(func(h *handles) cardinal.Write[combat.BossMetadata] { return h.BossMetadata },
		rowBossMetadata, nil, "boss_metadata", bossComponent),
	tableOf(func(h *handles) cardinal.Write[combat.ConstructTag] { return h.ConstructTag },
		rowConstructTag, nil, "construct"),
	tableOf(func(h *handles) cardinal.Write[combat.RoomBound] { return h.RoomBound },
		rowRoomBound, nil, "enemy_room_bound"),
	tableOf(func(h *handles) cardinal.Write[combat.MobAbilityState] { return h.MobAbilityState },
		rowMobAbilityState, nil, "mob_ability_state"),
	tableOf(func(h *handles) cardinal.Write[combat.AoEZone] { return h.AoEZone },
		rowAoEZone, nil, "aoe"),
	tableOf(func(h *handles) cardinal.Write[combat.Health] { return h.Health },
		rowHealth, nil, "health"),
	tableOf(func(h *handles) cardinal.Write[combat.Stats] { return h.Stats },
		rowStats, nil, "combat_stats"),
	tableOf(func(h *handles) cardinal.Write[combat.Stunned] { return h.Stunned },
		rowStunned, isZero[combat.Stunned], "stunned"),
	tableOf(func(h *handles) cardinal.Write[combat.RendMark] { return h.RendMark },
		rowRendMark, isZero[combat.RendMark], "rend_mark"),
	tableOf(func(h *handles) cardinal.Write[combat.Invulnerable] { return h.Invulnerable },
		rowInvulnerable, isZero[combat.Invulnerable], "invulnerable"),
	tableOf(func(h *handles) cardinal.Write[combat.StackState] { return h.StackState },
		rowStackState, noStacks, "stack_state"),
	tableOf(func(h *handles) cardinal.Write[combat.DoT] { return h.DoT },
		rowDoT, nil, "dot"),
	tableOf(func(h *handles) cardinal.Write[combat.Buff] { return h.Buff },
		rowBuff, nil, "buff"),
	tableOf(func(h *handles) cardinal.Write[combat.BuffList] { return h.BuffList },
		rowBuffList, isZero[combat.BuffList], "buff_list"),
	tableOf(func(h *handles) cardinal.Write[combat.AbilityInstance] { return h.AbilityInstance },
		rowAbilityInstance, nil, "ability_instance"),
	tableOf(func(h *handles) cardinal.Write[combat.AbilityRuntime] { return h.AbilityRuntime },
		rowAbilityRuntime, nil, "ability_runtime"),
	// The row is made from a component of another entity, the history that names the player as its
	// owner, so it lists no component of its own: (*oracle).feedHistories feeds it.
	tableOf(func(h *handles) cardinal.Write[combat.MeleeHistory] { return h.MeleeHistory },
		rowMeleeHistory, nil),
}

// portSingle is one of the port's singletons, as portTable is a table.
type portSingle struct {
	name string
	deps []string

	project func(o *oracle) (any, bool)

	read  func(h *handles) any
	write func(h *handles, v any)

	get func(w *cardinaltest.World) any
	set func(w *cardinaltest.World, v any)
}

func singleOf[T any](
	pick func(*handles) cardinal.WriteSingleton[T], one func(*oracle) (T, bool), deps ...string,
) portSingle {
	return portSingle{
		name: reflect.TypeFor[T]().Name(),
		deps: deps,
		project: func(o *oracle) (any, bool) {
			v, ok := one(o)

			return v, ok
		},
		read:  func(h *handles) any { return pick(h).Get() },
		write: func(h *handles, v any) { pick(h).Set(v.(T)) },
		get:   func(w *cardinaltest.World) any { return cardinaltest.GetSingleton[T](w) },
		set:   func(w *cardinaltest.World, v any) { cardinaltest.SetSingleton(w, v.(T)) },
	}
}

// portSingles are the port's five singletons.
var portSingles = []portSingle{
	singleOf(func(h *handles) cardinal.WriteSingleton[combat.GamePhase] { return h.GamePhase },
		(*oracle).oneGamePhase, derivedComponent),
	singleOf(func(h *handles) cardinal.WriteSingleton[combat.DebugFlags] { return h.DebugFlags },
		(*oracle).oneDebugFlags, derivedComponent, "debug_flags"),
	singleOf(func(h *handles) cardinal.WriteSingleton[combat.ActiveContacts] { return h.ActiveContacts },
		(*oracle).oneActiveContacts, "active_contacts"),
	singleOf(func(h *handles) cardinal.WriteSingleton[combat.DelayedQueue] { return h.DelayedQueue },
		(*oracle).oneDelayedQueue, "DelayedEvents"),
	singleOf(func(h *handles) cardinal.WriteSingleton[combat.ContactCooldowns] { return h.ContactCooldowns },
		(*oracle).oneContactCooldowns, "ContactDamageCooldowns"),
}

// portSignal is one of the port's signals and the Rampage system event it stands for.
type portSignal struct {
	name string
	// from is Rampage's system event, or "" for a signal no recorded event maps to.
	from string

	bridge func(o *oracle, p rv) any
	send   func(s *sends, v any)
	sent   func(w *cardinaltest.World) []any
}

func signalOf[T any](from string, pick func(*sends) cardinal.Send[T], bridge func(*oracle, rv) T) portSignal {
	sig := portSignal{
		name: reflect.TypeFor[T]().Name(),
		from: from,
		send: func(s *sends, v any) { pick(s).Send(v.(T)) },
		sent: func(w *cardinaltest.World) []any {
			var out []any
			for _, v := range cardinaltest.Signals[T](w) {
				out = append(out, v)
			}

			return out
		},
	}

	if bridge != nil {
		sig.bridge = func(o *oracle, p rv) any { return bridge(o, p) }
	}

	return sig
}

// portSignals are the port's ten signals.
var portSignals = []portSignal{
	signalOf("execute_hook_system_event",
		func(s *sends) cardinal.Send[combat.ExecuteHookSignal] { return s.ExecuteHook }, (*oracle).sigExecuteHook),
	signalOf("hook_system_event",
		func(s *sends) cardinal.Send[combat.DispatchedHookSignal] { return s.DispatchedHook },
		(*oracle).sigDispatchedHook),
	signalOf("apply_damage_system_event",
		func(s *sends) cardinal.Send[combat.ApplyDamageSignal] { return s.ApplyDamage }, (*oracle).applyDamage),
	signalOf("remove_dot_system_event",
		func(s *sends) cardinal.Send[combat.RemoveDoTSignal] { return s.RemoveDoT }, (*oracle).sigRemoveDoT),
	signalOf("enemy_death_system",
		func(s *sends) cardinal.Send[combat.EnemyDeathSignal] { return s.EnemyDeath }, (*oracle).sigEnemyDeath),
	signalOf("boss_death_system",
		func(s *sends) cardinal.Send[combat.BossDeathSignal] { return s.BossDeath }, (*oracle).sigBossDeath),
	signalOf("damage_applied_system_event",
		func(s *sends) cardinal.Send[combat.DamageAppliedSignal] { return s.DamageApplied },
		(*oracle).sigDamageApplied),
	signalOf("projectile_damage_resolved_system_event",
		func(s *sends) cardinal.Send[combat.ProjectileDamageResolvedSignal] { return s.ProjectileResolved },
		(*oracle).sigProjectileResolved),
	signalOf("health_update_request_system_event",
		func(s *sends) cardinal.Send[combat.HealthUpdateRequestSignal] { return s.HealthUpdate },
		(*oracle).sigHealthUpdate),
	// Rampage hands its melee system a swing through a queue, not a system event: the signal is
	// made from the queue's items ((*oracle).feedContacts), and is an input only.
	signalOf(contactQueue,
		func(s *sends) cardinal.Send[combat.MeleeContactSignal] { return s.MeleeContact },
		(*oracle).sigMeleeContact),
}

// unbridgedSystemEvents are the system events Rampage's combat systems send that the port has no
// signal for. BOUNDARY.md says where each one's effect is in the port.
var unbridgedSystemEvents = map[string]bool{
	"add_dot_system_event":                     true,
	"player_downed_system":                     true,
	"apply_status_effect_request_system_event": true,
	"melee_contact_resolved":                   true,
}

// portEvent is one of the port's client events and the Rampage event it stands for.
type portEvent struct {
	name string
	// from is Rampage's event, or "" for an event no recorded run emits.
	from string

	bridge  func(o *oracle, p rv) any
	emitted func(w *cardinaltest.World) []any
}

func eventOf[T any](from string, bridge func(*oracle, rv) T) portEvent {
	ev := portEvent{
		name: reflect.TypeFor[T]().Name(),
		from: from,
		emitted: func(w *cardinaltest.World) []any {
			var out []any
			for _, v := range cardinaltest.Events[T](w) {
				out = append(out, v)
			}

			return out
		},
	}

	if bridge != nil {
		ev.bridge = func(o *oracle, p rv) any { return bridge(o, p) }
	}

	return ev
}

// portEvents are the port's sixteen client events. An event with no bridge is one no recorded run
// has Rampage's combat systems emit: the port emitting it is a divergence, and a trace in which
// Rampage emits an event with no bridge stops the replay.
var portEvents = []portEvent{
	eventOf("damage_applied", (*oracle).evDamageApplied),
	eventOf("enemy_health_update", (*oracle).evEnemyHealthUpdate),
	eventOf("enemy_death", (*oracle).evEnemyDeath),
	eventOf("boss_health_update", (*oracle).evBossHealthUpdate),
	eventOf("boss_death", (*oracle).evBossDeath),
	eventOf("construct_health_update", (*oracle).evConstructHealthUpdate),
	eventOf("health_update", (*oracle).evHealthUpdate),
	eventOf("player_downed", (*oracle).evPlayerDowned),
	eventOf("status_effect_applied", (*oracle).evStatusApplied),
	eventOf("status_effect_removed", (*oracle).evStatusRemoved),
	eventOf("speed_boost_applied", (*oracle).evSpeedBoost),
	eventOf("stacks_changed", (*oracle).evStacksChanged),
	eventOf("visual_pet_shield_state", (*oracle).evShieldState),
	eventOf("active_ability_cooldown_finished", (*oracle).evCooldownFinished),
	eventOf[combat.AbilityCooldownReduced]("", nil),
	eventOf("vfx_spawned", (*oracle).evVFXSpawned),
}

// rampageSystems are Rampage's combat systems in the order the recorder lists them in a trace's
// header, each with the place of its counterpart in portSystems, or -1 for a system the port folds
// into another or does without.
var rampageSystems = []struct {
	name string
	port int
}{
	{"*system.System", 0}, // the melee contact system, whose type is named System in its own package
	{"*system.DelayedEventQueuePreSpawnStaleRefsSystem", -1},
	{"*system.EnemyCollisionSystem", 1},
	{"*system.AttackPlayerSystem", 2},
	{"*system.StunExpirySystem", 3},
	{"*system.StackExpirySystem", 4},
	{"*system.BuffManagerSystem", 5},
	{"*system.InvulnerabilityExpirySystem", 6},
	{"*system.DoTTickSystem", 7},
	{"*system.AbilityCooldownSystem", 8},
	{"*system.InflictStatusEffectCommandSystem", 9},
	{"*system.DelayedEventQueueSystem", 10},
	{"*system.HookExecutorSystem", 11},
	{"*system.RendHookSystem", 12},
	{"*system.StackHookSystem", 13},
	{"*system.ApplyDamageHookSystem", 14},
	{"*system.ApplyStunHookSystem", 15},
	{"*system.RemoveStatusEffectHookSystem", 16},
	{"*system.ApplyStatBoostHookSystem", 17},
	{"*system.ApplyDotHookSystem", 18},
	{"*system.DotAddSystem", -1}, // the port's ApplyDotHookSystem adds the DoT itself
	{"*system.RemoveDotHookSystem", 19},
	{"*system.MobFuseDetonationSystem", 20},
	{"*system.DamageProcessingSystem", 21},
	{"*system.MobDeathExplosionSystem", 22},
	{"*system.CombatMetricTrackingSystem", 23},
	{"*system.PlayerHealthSystem", 24},
	{"*system.HealthUpdateEmitterSystem", 25},
	{"*system.DotRemovalSystem", 26},
	{"*system.EnemyCleanupSystem", 27},
	{"*system.DelayedEventQueueStaleRefsSystem", -1},
}
