package cardinal_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// These tests run a small game whose systems use Slice and Map the way game code does: inventory
// stacks, a capped log, cooldowns, quest steps, a skill tree and a party that is emptied and refilled,
// fed by commands, events and system events that carry collections. A model of the same game on plain
// Go slices and maps runs beside it, and every tick the world must hold what the model holds, send
// the events the model expects, and survive a snapshot restore without drifting from the world that
// never stopped. Two peek systems edit everything they read without calling Set, before and after
// the game's systems, so any edit that leaks into the world also shows up as a mismatch.

const (
	ucPlayers = 3
	ucLogCap  = 6
	ucFromCap = 3
	ucRankCap = 4
	ucRoleCap = 3
	ucQuestAt = 5    // steps that finish a quest
	ucReward  = 900  // item granted for a finished quest
	ucNoItem  = 0xFF // item a peek or a late edit adds, which must never reach the world
)

// -------------------------------------------------------------------------------------------------
// Components
// -------------------------------------------------------------------------------------------------

type ucPlayer struct{ Who uint8 }

func (ucPlayer) Name() string { return "uc_player" }

// ucItemID is a named key type, which a Map stores and restores like its underlying type.
type ucItemID uint16

type ucStack struct {
	Count int32
	From  immutable.Slice[string] // the last ucFromCap sources
}

type ucInventory struct {
	Items immutable.Map[ucItemID, ucStack]
}

func (ucInventory) Name() string { return "uc_inventory" }

type ucAction struct {
	Tick uint64
	What string
}

type ucLog struct{ Entries immutable.Slice[ucAction] }

func (ucLog) Name() string { return "uc_log" }

type ucCooldowns struct{ ReadyAt immutable.Map[string, uint64] }

func (ucCooldowns) Name() string { return "uc_cooldowns" }

type ucQuests struct {
	Steps immutable.Map[string, immutable.Slice[uint8]]
}

func (ucQuests) Name() string { return "uc_quests" }

type ucSkills struct {
	Tree immutable.Map[string, immutable.Map[string, immutable.Slice[int32]]]
}

func (ucSkills) Name() string { return "uc_skills" }

type ucMember struct {
	Name  string
	Roles immutable.Slice[string] // the last ucRoleCap roles taken
}

type ucParty struct{ Members immutable.Slice[ucMember] }

func (ucParty) Name() string { return "uc_party" }

// -------------------------------------------------------------------------------------------------
// Commands, events and system events
// -------------------------------------------------------------------------------------------------

type ucPickup struct {
	Who   uint8
	From  string
	Items immutable.Map[ucItemID, int32] // a count of zero or less removes the stack
}

func (ucPickup) Name() string { return "uc_pickup" }

type ucCast struct {
	Who      uint8
	Ability  string
	Cooldown uint8
}

func (ucCast) Name() string { return "uc_cast" }

type ucProgress struct {
	Who   uint8
	Quest string
	Steps immutable.Slice[uint8]
}

func (ucProgress) Name() string { return "uc_progress" }

type ucLearn struct {
	Who    uint8
	Branch string
	Skill  string
	Ranks  immutable.Slice[int32]
}

func (ucLearn) Name() string { return "uc_learn" }

type ucJoin struct {
	Who    uint8
	Member string
	Role   string
}

func (ucJoin) Name() string { return "uc_join" }

type ucInventoryChanged struct {
	Who   uint8
	Items immutable.Map[ucItemID, ucStack]
}

func (ucInventoryChanged) Name() string { return "uc_inventory_changed" }

type ucCastResult struct {
	Ability string
	ReadyAt immutable.Map[string, uint64]
}

func (ucCastResult) Name() string { return "uc_cast_result" }

type ucQuestDone struct {
	Who   uint8
	Quest string
	Steps immutable.Slice[uint8]
}

func (ucQuestDone) Name() string { return "uc_quest_done" }

// ucQuestFinished is the system event the quest system emits for the reward and audit systems.
type ucQuestFinished struct {
	Who   uint8
	Quest string
	Steps immutable.Slice[uint8]
}

func (ucQuestFinished) Name() string { return "uc_quest_finished" }

// -------------------------------------------------------------------------------------------------
// Systems
// -------------------------------------------------------------------------------------------------

type ucHandles struct {
	player    cardinal.Component[ucPlayer]
	inventory cardinal.Component[ucInventory]
	log       cardinal.Component[ucLog]
	cooldowns cardinal.Component[ucCooldowns]
	quests    cardinal.Component[ucQuests]
	skills    cardinal.Component[ucSkills]
	party     cardinal.Component[ucParty]

	pickup   cardinal.Command[ucPickup]
	cast     cardinal.Command[ucCast]
	progress cardinal.Command[ucProgress]
	learn    cardinal.Command[ucLearn]
	join     cardinal.Command[ucJoin]

	invChanged cardinal.Event[ucInventoryChanged]
	castResult cardinal.Event[ucCastResult]
	questDone  cardinal.Event[ucQuestDone]

	questFinished cardinal.SystemEvent[ucQuestFinished]
}

func ucRegister(w *cardinal.World) {
	h := &ucHandles{
		player:        w.RegisterComponent[ucPlayer](),
		inventory:     w.RegisterComponent[ucInventory](),
		log:           w.RegisterComponent[ucLog](),
		cooldowns:     w.RegisterComponent[ucCooldowns](),
		quests:        w.RegisterComponent[ucQuests](),
		skills:        w.RegisterComponent[ucSkills](),
		party:         w.RegisterComponent[ucParty](),
		pickup:        w.RegisterCommand[ucPickup](),
		cast:          w.RegisterCommand[ucCast](),
		progress:      w.RegisterCommand[ucProgress](),
		learn:         w.RegisterCommand[ucLearn](),
		join:          w.RegisterCommand[ucJoin](),
		invChanged:    w.RegisterEvent[ucInventoryChanged](),
		castResult:    w.RegisterEvent[ucCastResult](),
		questDone:     w.RegisterEvent[ucQuestDone](),
		questFinished: w.RegisterSystemEvent[ucQuestFinished](),
	}

	w.RegisterSystem(&ucSpawn{h: h}, cardinal.WithPhase(cardinal.Init))
	w.RegisterSystem(&ucPeekBefore{h: h}, cardinal.WithPhase(cardinal.PreUpdate))
	w.RegisterSystem(&ucInventorySystem{h: h})
	w.RegisterSystem(&ucAbilitySystem{h: h})
	w.RegisterSystem(&ucQuestSystem{h: h})
	w.RegisterSystem(&ucRewardSystem{h: h})
	w.RegisterSystem(&ucAuditSystem{h: h})
	w.RegisterSystem(&ucSkillSystem{h: h})
	w.RegisterSystem(&ucPartySystem{h: h})
	w.RegisterSystem(&ucPickupLogSystem{h: h})
	w.RegisterSystem(&ucPeekAfter{h: h}, cardinal.WithPhase(cardinal.PostUpdate))
}

func (h *ucHandles) find(who uint8) cardinal.EntityID {
	for eid, p := range h.player.All() {
		if p.Who == who%ucPlayers {
			return eid
		}
	}

	panic(fmt.Sprintf("player %d was not spawned", who%ucPlayers))
}

func ucRecipient(who uint8) cardinal.PlayerID {
	return "p" + strconv.Itoa(int(who%ucPlayers))
}

func ucAppendLog(l *ucLog, tick uint64, what string) {
	l.Entries.Append(ucAction{Tick: tick, What: what})

	if n := l.Entries.Len(); n > ucLogCap {
		l.Entries.Delete(0, n-ucLogCap)
	}
}

func ucAddToStack(s ucStack, n int32, from string) ucStack {
	s.Count += n
	s.From.Append(from)

	if k := s.From.Len(); k > ucFromCap {
		s.From.Delete(0, k-ucFromCap)
	}

	return s
}

type ucSpawn struct{ h *ucHandles }

func (s *ucSpawn) Run(w *cardinal.World) {
	for who := range uint8(ucPlayers) {
		e := w.Create()
		s.h.player.Set(e, ucPlayer{Who: who})
		s.h.inventory.Set(e, ucInventory{})
		s.h.log.Set(e, ucLog{})
		s.h.cooldowns.Set(e, ucCooldowns{})
		s.h.quests.Set(e, ucQuests{})
		s.h.skills.Set(e, ucSkills{})
		s.h.party.Set(e, ucParty{})
	}
}

// ucInventorySystem stacks picked-up items, removes a stack whose count drops to zero, and tells
// clients which inventories changed.
type ucInventorySystem struct{ h *ucHandles }

func (s *ucInventorySystem) Run(*cardinal.World) {
	var changed [ucPlayers]bool

	for cmd := range s.h.pickup.All() {
		e := s.h.find(cmd.Payload.Who)

		inv := s.h.inventory.MustGet(e)
		for id, n := range cmd.Payload.Items.All() {
			st, _ := inv.Items.Get(id)
			if st.Count+n <= 0 {
				inv.Items.Delete(id)
				continue
			}

			inv.Items.Set(id, ucAddToStack(st, n, cmd.Payload.From))
		}

		changed[cmd.Payload.Who%ucPlayers] = true
		// This reader's copy. The pickup log system reads the same command later this tick.
		cmd.Payload.Items.Clear()
	}

	for who, ok := range changed {
		if !ok {
			continue
		}

		invCopy := *s.h.inventory.MustGet(s.h.find(uint8(who)))
		s.h.invChanged.Broadcast(ucInventoryChanged{Who: uint8(who), Items: invCopy.Items})
		// Edits on a value copy after Broadcast, through Slices nested in the values, must not
		// reach the event or the world.
		for id, st := range invCopy.Items.All() {
			st.From.Set(0, "after broadcast")
			st.Count = -1
			invCopy.Items.Set(id, st)
		}

		invCopy.Items.Set(ucNoItem, ucStack{Count: 1})
	}
}

// ucAbilitySystem expires cooldowns by deleting while ranging, as with a Go map, then casts an
// ability when it is off cooldown and tells the caster every cooldown it now has.
type ucAbilitySystem struct{ h *ucHandles }

func (s *ucAbilitySystem) Run(w *cardinal.World) {
	tick := w.TickHeight()

	for _, cd := range s.h.cooldowns.All() {
		for ability, at := range cd.ReadyAt.All() {
			if at <= tick {
				cd.ReadyAt.Delete(ability)
			}
		}
	}

	for cmd := range s.h.cast.All() {
		p := cmd.Payload
		e := s.h.find(p.Who)

		cd, l := s.h.cooldowns.MustGet(e), s.h.log.MustGet(e)
		if cd.ReadyAt.Has(p.Ability) {
			ucAppendLog(l, tick, "blocked "+p.Ability)
		} else {
			cd.ReadyAt.Set(p.Ability, tick+uint64(p.Cooldown)+1)
			ucAppendLog(l, tick, "cast "+p.Ability)
			s.h.castResult.SendTo(ucRecipient(p.Who), ucCastResult{Ability: p.Ability, ReadyAt: cd.ReadyAt})
		}

		cdCopy := *cd
		for k := range cdCopy.ReadyAt.Keys() {
			cdCopy.ReadyAt.Set(k, 0) // on a value copy after SendTo, so it must reach neither
		}
	}
}

// ucQuestSystem adds steps to a quest and, once it has ucQuestAt of them, removes the quest and
// emits ucQuestFinished.
type ucQuestSystem struct{ h *ucHandles }

func (s *ucQuestSystem) Run(*cardinal.World) {
	for cmd := range s.h.progress.All() {
		p := cmd.Payload
		e := s.h.find(p.Who)
		q := s.h.quests.MustGet(e)

		steps, _ := q.Steps.Get(p.Quest)
		for v := range p.Steps.Values() {
			steps.Append(v)
		}

		if steps.Len() < ucQuestAt {
			q.Steps.Set(p.Quest, steps)
			continue
		}

		q.Steps.Delete(p.Quest)

		done := ucQuestFinished{Who: p.Who % ucPlayers, Quest: p.Quest, Steps: steps}
		s.h.questFinished.Emit(done)
		done.Steps.Set(0, 0xEE) // the emitter keeps editing its own value
	}
}

// ucRewardSystem grants an item for each finished quest, then edits the system event it read.
type ucRewardSystem struct{ h *ucHandles }

func (s *ucRewardSystem) Run(w *cardinal.World) {
	tick := w.TickHeight()

	for done := range s.h.questFinished.All() {
		e := s.h.find(done.Who)
		inv, l := s.h.inventory.MustGet(e), s.h.log.MustGet(e)
		st, _ := inv.Items.Get(ucReward)
		n := int32(done.Steps.Len())
		inv.Items.Set(ucReward, ucAddToStack(st, n, "quest "+done.Quest))
		ucAppendLog(l, tick, "reward "+done.Quest)
		// This reader's copy. The audit system reads the same event after this one.
		done.Steps.Set(0, 0xDD)
		done.Steps.Reset()
	}
}

// ucAuditSystem tells clients about every finished quest, with the steps that finished it.
type ucAuditSystem struct{ h *ucHandles }

func (s *ucAuditSystem) Run(*cardinal.World) {
	for done := range s.h.questFinished.All() {
		s.h.questDone.Broadcast(ucQuestDone(done))
	}
}

// ucSkillSystem appends ranks to a skill in a two-level tree, keeping the last ucRankCap.
type ucSkillSystem struct{ h *ucHandles }

func (s *ucSkillSystem) Run(*cardinal.World) {
	for cmd := range s.h.learn.All() {
		p := cmd.Payload
		e := s.h.find(p.Who)
		sk := s.h.skills.MustGet(e)
		branch, _ := sk.Tree.Get(p.Branch)

		ranks, _ := branch.Get(p.Skill)
		for r := range p.Ranks.Values() {
			ranks.Append(r)
		}

		if n := ranks.Len(); n > ucRankCap {
			ranks.Delete(0, n-ucRankCap)
		}

		branch.Set(p.Skill, ranks)
		sk.Tree.Set(p.Branch, branch)
	}
}

// ucPartySystem disbands every party each fifth tick, then adds members in join order and records
// the roles each one takes.
type ucPartySystem struct{ h *ucHandles }

func (s *ucPartySystem) Run(w *cardinal.World) {
	if w.TickHeight()%5 == 0 {
		for _, p := range s.h.party.All() {
			p.Members.Reset()
		}
	}

	for cmd := range s.h.join.All() {
		e := s.h.find(cmd.Payload.Who)
		p := s.h.party.MustGet(e)

		i := p.Members.IndexFunc(func(m ucMember) bool { return m.Name == cmd.Payload.Member })
		if i < 0 {
			p.Members.Append(ucMember{Name: cmd.Payload.Member})
			i = p.Members.Len() - 1
		}

		m := p.Members.At(i)
		m.Roles.Append(cmd.Payload.Role)

		if n := m.Roles.Len(); n > ucRoleCap {
			m.Roles.Delete(0, n-ucRoleCap)
		}

		p.Members.Set(i, m)

		// Edits on value copies after mutation, including through the Slice nested in a member,
		// must not reach the world.
		m.Roles.Set(0, "after set")

		pCopy := *p
		pCopy.Members.Append(ucMember{Name: "after set"})
	}
}

// ucPickupLogSystem is the second reader of ucPickup. The inventory system emptied its own copy of
// each command's Items, which must not change what this one reads.
type ucPickupLogSystem struct{ h *ucHandles }

func (s *ucPickupLogSystem) Run(w *cardinal.World) {
	tick := w.TickHeight()

	for cmd := range s.h.pickup.All() {
		e := s.h.find(cmd.Payload.Who)
		l := s.h.log.MustGet(e)
		ucAppendLog(l, tick, fmt.Sprintf("picked %d from %s", cmd.Payload.Items.Len(), cmd.Payload.From))
	}
}

type (
	ucPeekBefore struct{ h *ucHandles }
	ucPeekAfter  struct{ h *ucHandles }
)

func (s *ucPeekBefore) Run(*cardinal.World) { ucPeek(s.h) }
func (s *ucPeekAfter) Run(*cardinal.World)  { ucPeek(s.h) }

// ucPeek edits value copies of every immutable collection it reads, at every level, verifying
// structural copy-on-write isolation without mutating the stored components.
func ucPeek(h *ucHandles) {
	for cmd := range h.pickup.All() {
		for id := range cmd.Payload.Items.Keys() {
			cmd.Payload.Items.Set(id, -1000)
		}
	}

	for cmd := range h.progress.All() {
		if cmd.Payload.Steps.Len() > 0 {
			cmd.Payload.Steps.Set(0, 0xEE)
		}
	}

	for e := range h.player.All() {
		inv := *h.inventory.MustGet(e)
		for id, s := range inv.Items.All() {
			s.From.Set(0, "peek")
			s.Count = -7
			inv.Items.Set(id, s)
		}

		inv.Items.Set(ucNoItem, ucStack{Count: 1})

		l := *h.log.MustGet(e)
		if l.Entries.Len() > 0 {
			l.Entries.Set(0, ucAction{What: "peek"})
		}

		l.Entries.Reverse()

		cd := *h.cooldowns.MustGet(e)
		for k := range cd.ReadyAt.Keys() {
			cd.ReadyAt.Set(k, 0)
		}

		cd.ReadyAt.Set("peek", 1)

		q := *h.quests.MustGet(e)
		for name, steps := range q.Steps.All() {
			if steps.Len() > 0 {
				steps.Set(0, 0xEE)
			}

			steps.Append(0xEE)
			q.Steps.Set(name, steps)
		}

		sk := *h.skills.MustGet(e)
		for b, branch := range sk.Tree.All() {
			for s, ranks := range branch.All() {
				if ranks.Len() > 0 {
					ranks.Set(0, -1)
				}

				branch.Set(s, ranks)
			}

			branch.Set("peek", immutable.SliceOf[int32](1))
			sk.Tree.Set(b, branch)
		}

		p := *h.party.MustGet(e)
		for i, m := range p.Members.All() {
			m.Roles.Set(0, "peek")
			m.Name = "peek"
			p.Members.Set(i, m)
		}
	}
}

// -------------------------------------------------------------------------------------------------
// Model: the same game on plain Go slices and maps
// -------------------------------------------------------------------------------------------------

type ucModelStack struct {
	Count int32
	From  []string
}

type ucModelPlayer struct {
	Items   map[ucItemID]ucModelStack
	Log     []ucAction
	ReadyAt map[string]uint64
	Quests  map[string][]uint8
	Tree    map[string]map[string][]int32
	Members []ucModelMember
}

type ucModelMember struct {
	Name  string
	Roles []string
}

func newUCModelPlayer() ucModelPlayer {
	return ucModelPlayer{
		Items:   map[ucItemID]ucModelStack{},
		ReadyAt: map[string]uint64{},
		Quests:  map[string][]uint8{},
		Tree:    map[string]map[string][]int32{},
	}
}

type ucModelCast struct {
	Recipient cardinal.PlayerID
	Ability   string
	ReadyAt   map[string]uint64
}

type ucModelQuest struct {
	Who   uint8
	Quest string
	Steps []uint8
}

// ucModelEvents is what a tick sends, in the order the systems send it.
type ucModelEvents struct {
	Inventories map[uint8]map[ucItemID]ucModelStack
	Casts       []ucModelCast
	Quests      []ucModelQuest
}

type ucModel struct{ players [ucPlayers]ucModelPlayer }

func newUCModel() *ucModel {
	m := &ucModel{}
	for i := range m.players {
		m.players[i] = newUCModelPlayer()
	}

	return m
}

func lastN[T any](s []T, n int) []T { return s[max(0, len(s)-n):] }

func ucModelLog(p *ucModelPlayer, tick uint64, what string) {
	p.Log = lastN(append(slices.Clone(p.Log), ucAction{Tick: tick, What: what}), ucLogCap)
}

func ucModelAdd(s ucModelStack, n int32, from string) ucModelStack {
	return ucModelStack{Count: s.Count + n, From: lastN(append(slices.Clone(s.From), from), ucFromCap)}
}

// step runs one tick of the game in the order ucRegister registers its systems.
func (m *ucModel) step(tick uint64, in ucInputs) ucModelEvents {
	ev := ucModelEvents{Inventories: map[uint8]map[ucItemID]ucModelStack{}}

	for _, c := range in.pickups {
		p := &m.players[c.Who%ucPlayers]
		for id, n := range c.Items.All() {
			if p.Items[id].Count+n <= 0 {
				delete(p.Items, id)
				continue
			}

			p.Items[id] = ucModelAdd(p.Items[id], n, c.From)
		}

		ev.Inventories[c.Who%ucPlayers] = maps.Clone(p.Items)
	}

	for i := range m.players {
		maps.DeleteFunc(m.players[i].ReadyAt, func(_ string, at uint64) bool { return at <= tick })
	}

	for _, c := range in.casts {
		p := &m.players[c.Who%ucPlayers]
		if _, ok := p.ReadyAt[c.Ability]; ok {
			ucModelLog(p, tick, "blocked "+c.Ability)
			continue
		}

		p.ReadyAt[c.Ability] = tick + uint64(c.Cooldown) + 1
		ucModelLog(p, tick, "cast "+c.Ability)
		ev.Casts = append(ev.Casts, ucModelCast{ucRecipient(c.Who), c.Ability, maps.Clone(p.ReadyAt)})
	}

	for _, c := range in.progress {
		p := &m.players[c.Who%ucPlayers]

		steps := append(slices.Clone(p.Quests[c.Quest]), slices.Collect(c.Steps.Values())...)
		if len(steps) < ucQuestAt {
			p.Quests[c.Quest] = steps
			continue
		}

		delete(p.Quests, c.Quest)
		ev.Quests = append(ev.Quests, ucModelQuest{c.Who % ucPlayers, c.Quest, steps})
	}

	for _, q := range ev.Quests {
		p := &m.players[q.Who]
		p.Items[ucReward] = ucModelAdd(
			p.Items[ucReward],
			int32(len(q.Steps)),
			"quest "+q.Quest,
		)
		ucModelLog(p, tick, "reward "+q.Quest)
	}

	for _, c := range in.learn {
		p := &m.players[c.Who%ucPlayers]
		if p.Tree[c.Branch] == nil {
			p.Tree[c.Branch] = map[string][]int32{}
		}

		ranks := append(slices.Clone(p.Tree[c.Branch][c.Skill]), slices.Collect(c.Ranks.Values())...)
		p.Tree[c.Branch][c.Skill] = lastN(ranks, ucRankCap)
	}

	if tick%5 == 0 {
		for i := range m.players {
			m.players[i].Members = nil
		}
	}

	for _, c := range in.joins {
		p := &m.players[c.Who%ucPlayers]
		p.Members = slices.Clone(p.Members)

		i := slices.IndexFunc(p.Members, func(m ucModelMember) bool { return m.Name == c.Member })
		if i < 0 {
			p.Members = append(p.Members, ucModelMember{Name: c.Member})
			i = len(p.Members) - 1
		}

		p.Members[i].Roles = lastN(append(slices.Clone(p.Members[i].Roles), c.Role), ucRoleCap)
	}

	for _, c := range in.pickups {
		ucModelLog(&m.players[c.Who%ucPlayers], tick, fmt.Sprintf("picked %d from %s", c.Items.Len(), c.From))
	}

	return ev
}

// -------------------------------------------------------------------------------------------------
// Reading the world back as model values
// -------------------------------------------------------------------------------------------------

func ucGoMap[K immutable.Key, V, W any](m immutable.Map[K, V], conv func(V) W) map[K]W {
	out := make(map[K]W, m.Len())
	for k, v := range m.All() {
		out[k] = conv(v)
	}

	return out
}

// ucGoSlice returns nil for an empty Slice, as the model holds an emptied slice.
func ucGoSlice[T any](s immutable.Slice[T]) []T { return slices.Collect(s.Values()) }

func ucGoItems(items immutable.Map[ucItemID, ucStack]) map[ucItemID]ucModelStack {
	return ucGoMap(items, func(s ucStack) ucModelStack { return ucModelStack{s.Count, ucGoSlice(s.From)} })
}

func ucGoMembers(members immutable.Slice[ucMember]) []ucModelMember {
	var out []ucModelMember
	for m := range members.Values() {
		out = append(out, ucModelMember{m.Name, ucGoSlice(m.Roles)})
	}

	return out
}

func ucSame[T any](v T) T { return v }

func ucReadPlayers(t *testing.T, w *cardinal.World) [ucPlayers]ucModelPlayer {
	t.Helper()

	player := w.Component[ucPlayer]()
	inv := w.Component[ucInventory]()
	log := w.Component[ucLog]()
	cd := w.Component[ucCooldowns]()
	quests := w.Component[ucQuests]()
	skills := w.Component[ucSkills]()
	party := w.Component[ucParty]()

	var got [ucPlayers]ucModelPlayer

	n := 0
	for e, p := range player.All() {
		n++
		got[p.Who] = ucModelPlayer{
			Items:   ucGoItems(inv.MustGet(e).Items),
			Log:     ucGoSlice(log.MustGet(e).Entries),
			ReadyAt: ucGoMap(cd.MustGet(e).ReadyAt, ucSame[uint64]),
			Quests:  ucGoMap(quests.MustGet(e).Steps, ucGoSlice[uint8]),
			Tree: ucGoMap(
				skills.MustGet(e).Tree,
				func(b immutable.Map[string, immutable.Slice[int32]]) map[string][]int32 {
					return ucGoMap(b, ucGoSlice[int32])
				},
			),
			Members: ucGoMembers(party.MustGet(e).Members),
		}
	}

	require.Equal(t, ucPlayers, n, "players")

	return got
}

func ucReadEvents(w *cardinaltest.TestWorld) ucModelEvents {
	got := ucModelEvents{Inventories: map[uint8]map[ucItemID]ucModelStack{}}
	for _, sent := range w.Events[ucInventoryChanged]() {
		got.Inventories[sent.Payload.Who] = ucGoItems(sent.Payload.Items)
	}

	for _, sent := range w.Events[ucCastResult]() {
		got.Casts = append(got.Casts, ucModelCast{
			sent.Recipient, sent.Payload.Ability, ucGoMap(sent.Payload.ReadyAt, ucSame[uint64]),
		})
	}

	for _, sent := range w.Events[ucQuestDone]() {
		got.Quests = append(
			got.Quests,
			ucModelQuest{sent.Payload.Who, sent.Payload.Quest, ucGoSlice(sent.Payload.Steps)},
		)
	}

	return got
}

// -------------------------------------------------------------------------------------------------
// Inputs
// -------------------------------------------------------------------------------------------------

type ucInputs struct {
	pickups  []ucPickup
	casts    []ucCast
	progress []ucProgress
	learn    []ucLearn
	joins    []ucJoin
}

func ucPick(rng *rand.Rand, options ...string) string { return options[rng.IntN(len(options))] }

// ucRandomInputs builds a tick's commands. Who ranges past the last player to cover the wrap, and
// every Map is built from a Go map, whose order differs between runs.
func ucRandomInputs(rng *rand.Rand) ucInputs {
	var in ucInputs

	who := func() uint8 { return uint8(rng.IntN(ucPlayers + 1)) }

	for range rng.IntN(3) {
		items := map[ucItemID]int32{}
		for range rng.IntN(4) {
			items[ucItemID(rng.IntN(6))] = int32(rng.IntN(9) - 3)
		}

		in.pickups = append(in.pickups, ucPickup{
			Who: who(), From: ucPick(rng, "chest", "boss", "shop"), Items: immutable.MapFrom(maps.All(items)),
		})
	}

	for range rng.IntN(3) {
		in.casts = append(in.casts, ucCast{
			Who:      who(),
			Ability:  ucPick(rng, "fire", "ice", "heal"),
			Cooldown: uint8(rng.IntN(4)),
		})
	}

	for range rng.IntN(3) {
		var steps immutable.Slice[uint8]
		for range rng.IntN(4) {
			steps.Append(uint8(rng.IntN(200)))
		}

		in.progress = append(in.progress, ucProgress{Who: who(), Quest: ucPick(rng, "q1", "q2", "q3"), Steps: steps})
	}

	for range rng.IntN(2) {
		var ranks immutable.Slice[int32]
		for range rng.IntN(4) {
			ranks.Append(int32(rng.IntN(10)))
		}

		in.learn = append(in.learn, ucLearn{
			Who: who(), Branch: ucPick(rng, "war", "magic"), Skill: ucPick(rng, "a", "b", "c"), Ranks: ranks,
		})
	}

	for range rng.IntN(2) {
		in.joins = append(in.joins, ucJoin{
			Who: who(), Member: ucPick(rng, "ann", "ben", "cid", "dee"), Role: ucPick(rng, "tank", "heal", "dps"),
		})
	}

	return in
}

func (in ucInputs) send(w *cardinaltest.TestWorld) {
	for _, c := range in.pickups {
		w.SendCommand("client", c)
	}

	for _, c := range in.casts {
		w.SendCommand("client", c)
	}

	for _, c := range in.progress {
		w.SendCommand("client", c)
	}

	for _, c := range in.learn {
		w.SendCommand("client", c)
	}

	for _, c := range in.joins {
		w.SendCommand("client", c)
	}
}

// -------------------------------------------------------------------------------------------------
// Tests
// -------------------------------------------------------------------------------------------------

// ucSnapshot returns w's encoded snapshot: world state plus tick height and timestamp.
func ucSnapshot(t *testing.T, w *cardinaltest.TestWorld) []byte {
	t.Helper()

	data, err := w.Snapshot()
	require.NoError(t, err)

	return data
}

func ucNewWorld(t *testing.T) *cardinaltest.TestWorld {
	t.Helper()
	return cardinaltest.NewTestWorld(t, ucRegister)
}

// TestImmutableUseCases_MatchModelAcrossRestores checks the world against the model after every tick.
// Every tenth tick it also restores a new world from the live world's latest snapshot; each restored
// world then gets the same commands, and must match the model and encode to the live world's bytes on
// every tick after.
func TestImmutableUseCases_MatchModelAcrossRestores(t *testing.T) {
	t.Parallel()

	const ticks, restoreEvery = 80, 10

	rng := rand.New(rand.NewPCG(1, 2))
	model := newUCModel()
	live := ucNewWorld(t)
	worlds := []*cardinaltest.TestWorld{live}

	var sawQuest, sawRemoval, sawBlocked bool

	for step := range ticks {
		if step > 0 && step%restoreEvery == 0 {
			data, err := live.Snapshot()
			require.NoError(t, err)

			restored := cardinaltest.NewTestWorld(t, ucRegister)
			require.NoError(t, restored.Restore(data))
			require.Equal(t, live.TickHeight(), restored.TickHeight())
			require.Equal(t, model.players, ucReadPlayers(t, restored.World), "restored at step %d", step)
			worlds = append(worlds, restored)
		}

		in := ucRandomInputs(rng)

		var stacks int
		for _, p := range model.players {
			stacks += len(p.Items)
		}

		want := model.step(live.TickHeight(), in)
		sawQuest = sawQuest || len(want.Quests) > 0

		sawBlocked = sawBlocked || len(in.casts) > len(want.Casts)
		for _, p := range model.players {
			stacks -= len(p.Items)
		}

		sawRemoval = sawRemoval || stacks > 0

		for i, w := range worlds {
			in.send(w)
			w.Tick()
			require.Equal(t, model.players, ucReadPlayers(t, w.World), "world %d, step %d", i, step)
			require.Equal(t, want, ucReadEvents(w), "events of world %d, step %d", i, step)
			require.Equal(t, ucSnapshot(t, live), ucSnapshot(t, w), "world %d, step %d", i, step)
		}
	}

	// The script must actually reach the paths the systems branch on.
	require.True(t, sawQuest, "a quest finished")
	require.True(t, sawRemoval, "a stack was removed")
	require.True(t, sawBlocked, "a cast was blocked by its cooldown")
}

// TestImmutableUseCases_Deterministic runs the game twice. Commands carry Maps built from Go maps,
// whose order differs between the runs, and the state and events must still match after every step.
func TestImmutableUseCases_Deterministic(t *testing.T) {
	t.Parallel()
	cardinaltest.RequireDeterministic(t, ucRegister, func(w *cardinaltest.TestWorld) {
		rng := rand.New(rand.NewPCG(3, 4))
		for range 80 {
			ucRandomInputs(rng).send(w)
			w.Tick()
		}
	})
}

// TestImmutableUseCases_DST runs the game under DST, which fills every command's collections with
// random values and snapshots, restores and restarts the world at random.
func TestImmutableUseCases_DST(t *testing.T) { //nolint:paralleltest // RunDST sets environment variables.
	cardinaltest.RunDST(t, ucRegister, nil)
}
