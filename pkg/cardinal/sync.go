package cardinal

import (
	"fmt"
	"iter"
	"reflect"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/command"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/ecs"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/event"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/plugin"
	syncstate "github.com/argus-labs/world-engine/pkg/cardinal/sync"
)

// ExportSyncContract runs the application's ordinary type registrations without environment,
// listeners, storage, telemetry exporters, or simulation initialization.
func ExportSyncContract(register func(*World)) ([]byte, error) {
	if register == nil {
		return nil, fmt.Errorf("sync export requires type registration")
	}

	w := &World{world: ecs.NewWorld(), commands: command.NewManager(), events: event.NewManager(1)}
	w.service = newService(w, AuthModeDev, "")
	register(w)

	return w.SyncContract().CanonicalJSON()
}

// EnableSync supplies the authoritative gameplay-session audience. The predicate runs only
// on the tick, against current game state. No connection receives sync before it is admitted,
// and access lists (sync.Viewers, sync.Authorities) only narrow it: authority never bypasses
// admission. Call before StartGame. RegisterComponent remains the only roster of game components.
func (w *World) EnableSync(admit func(playerID string) bool) {
	if w.started {
		panic(ErrWorldStarted)
	}

	if admit == nil {
		panic("sync requires a session audience")
	}

	w.ensureSync().admit = admit
}

// SyncContract exports registered, tagged component types without starting the world.
func (w *World) SyncContract() syncstate.Contract {
	contract := syncstate.Contract{Version: syncstate.ProtocolVersion, Components: []syncstate.ComponentSchema{}}

	if w.sync != nil {
		for _, c := range w.sync.components {
			c.Fields = slices.Clone(c.Fields)
			contract.Components = append(contract.Components, c)
		}
	}

	slices.SortFunc(
		contract.Components,
		func(a, b syncstate.ComponentSchema) int { return strings.Compare(a.Name, b.Name) },
	)

	return contract
}

// AuthorityOf yields, in ascending entity ID order, the synced entities the player has authority
// over, named in sync.Authorities directly or through a group. It reads the world as written
// now, so writes earlier in the same tick count; it does not wait for the tick to publish them.
// It yields nothing for a player EnableSync does not admit. An entity destroyed or replaced while
// the caller consumes the sequence is skipped. Use it for player-level commands that act on
// whatever the player controls. Commands that embed sync.Target are still judged by what the
// server last published.
func (w *World) AuthorityOf(player string) iter.Seq[Entity] {
	return func(yield func(Entity) bool) {
		if !w.sync.enabled() || !w.sync.admit(player) {
			return
		}

		for _, id := range liveAuthority(w, player) {
			e := w.Entity(EntityID(id.Entity))
			if !e.Alive() || e.SyncID() != id {
				continue
			}

			if !yield(e) {
				return
			}
		}
	}
}

func (w *World) ensureSync() *syncPublisher {
	if w.sync != nil {
		return w.sync
	}

	p := &syncPublisher{
		admitted:      map[string]bool{},
		components:    map[ecs.ComponentID]syncstate.ComponentSchema{},
		dirtyGroups:   map[EntityID]struct{}{},
		groups:        map[EntityID]*syncGroup{},
		groupsReset:   true,
		policies:      map[string]*syncPolicy{},
		ownerPolicies: map[string]*syncPolicy{},
		roster:        syncRoster{slotOf: map[string]int{}},
	}
	p.marker = registerBuiltin[syncstate.Entity](w)
	p.group = registerBuiltin[syncstate.Group](w)
	p.viewers = registerBuiltin[syncstate.Viewers](w)
	p.authorities = registerBuiltin[syncstate.Authorities](w)
	w.sync = p
	w.world.Observe(p.observe)
	w.hookSync()

	return p
}

func registerBuiltin[T ecs.Component](w *World) ecs.ComponentID {
	id, err := w.world.RegisterComponent[T]()
	if err != nil {
		panic(err)
	}

	return id
}

func (w *World) registerSync(t reflect.Type, name string, cid ecs.ComponentID) {
	c, exposed, err := syncstate.Describe(t, name)
	if err != nil {
		panic(err)
	}

	if exposed {
		p := w.ensureSync()
		p.components[cid] = c
		p.wireCIDs, p.fingerprint = nil, ""
	}
}

// targeted is a command that embeds sync.Target.
type targeted interface {
	SyncTarget() syncstate.ID
}

// registerSyncCommand installs sync's command hook only when a registered command embeds
// sync.Target, so non-sync worlds without targeted commands pay no sync hook overhead.
func (w *World) registerSyncCommand(zero Command) {
	if _, ok := zero.(targeted); ok {
		w.hookSync()
	}
}

func targetEntityID(payload any) (EntityID, bool) {
	if t, ok := payload.(targeted); ok {
		return EntityID(t.SyncTarget().Entity), true
	}

	return 0, false
}

// stampedEvent is an event that names one entity lifetime through an embedded sync.Event.
type stampedEvent interface {
	SyncEntity() uint64
	SyncIdentity(entity uint64) syncstate.ID
}

// stampSync stamps an event about an entity with that entity's current lifetime, unless the
// sender already captured one with sync.For. Does nothing when sync is disabled.
func (w *World) stampSync(payload any) {
	if !w.sync.enabled() {
		return
	}

	if stamped, ok := payload.(interface {
		SyncEntity() uint64
		SetSyncIdentity(syncstate.ID)
	}); ok {
		stamped.SetSyncIdentity(w.Entity(EntityID(stamped.SyncEntity())).SyncID())
	}
}

// syncAudience narrows an event's recipients by sync access, judged at dispatch.
type syncAudience struct {
	publisher  *syncPublisher
	id         syncstate.ID // the lifetime the event is about, when stamped
	stamped    bool
	occurrence bool        // live feedback: only for readers whose sync stream is open
	ungated    bool        // the lifetime was alive and not synced when the event was emitted
	fallback   *syncPolicy // judged by this if the lifetime has no entry at dispatch; nil: nobody
}

// syncAudience returns who may receive an event at dispatch, or nil for the default delivery;
// payload points at the event. Because sync captures once per tick at Commit, an entity destroyed
// during the tick still has its last published entry in p.entries at emit time.
func (w *World) syncAudience(payload any) *syncAudience {
	p := w.sync
	if !p.enabled() {
		return nil
	}

	_, occurrence := payload.(interface{ SyncOccurrence() })
	audience := &syncAudience{publisher: p, occurrence: occurrence}

	stamped, ok := payload.(stampedEvent)
	if !ok {
		if occurrence {
			return audience
		}

		return nil
	}

	audience.id, audience.stamped = stamped.SyncIdentity(stamped.SyncEntity()), true
	n := EntityID(audience.id.Entity)

	last := p.entry(n)
	switch live, synced := p.lifetime(w, n); {
	case synced && live == audience.id:
		p.refreshGroups(w)
		audience.fallback = p.policyOf(readLists(w, n), last)
	case last != nil && last.id == audience.id:
		audience.fallback = last.policy
	case w.Entity(n).Alive() && w.Entity(n).SyncID() == audience.id:
		audience.ungated = true // alive, and never synced as this lifetime: not about synced state
	}

	return audience
}

// policy is what the event is judged by: the lifetime's entry if it has one now, else the
// fallback captured at emit. It returns false when access does not apply.
func (a *syncAudience) policy() (*syncPolicy, bool) {
	if !a.stamped {
		return nil, false
	}

	if e := a.publisher.entry(EntityID(a.id.Entity)); e != nil && e.id == a.id {
		return e.policy, true
	}

	return a.fallback, !a.ungated
}

// Admits reports whether player may receive the event on stream, or as a reply waiter when stream
// is nil. An occurrence needs the player's open sync stream; any stamped event needs view access
// to its entity and tick-cached admission.
func (a *syncAudience) Admits(player string, stream event.Stream) bool {
	p := a.publisher

	pol, gated := a.policy()
	if a.occurrence {
		slot, seated := p.roster.slotOf[player]
		if !seated || !p.roster.live.has(slot) ||
			(stream != nil && p.roster.readers[slot].subscriber != stream) {
			return false
		}

		return !gated || p.access(pol, player) >= syncstate.View
	}

	return !gated || (p.access(pol, player) >= syncstate.View && p.isAdmitted(player))
}

// hookSync registers sync's hooks with the tick, once.
func (w *World) hookSync() {
	if w.syncHooked {
		return
	}

	if w.hooks == nil {
		w.hooks = plugin.New(w.world)
	}

	w.syncHooked = true
	w.hooks.Register(plugin.Hooks{
		Name:   "sync",
		Begin:  w.beginSync,
		Admit:  w.judgeSyncTarget,
		Emit:   w.emitSync,
		Commit: w.commitSync,
		Settle: w.settleSync,
	})
}

func (w *World) beginSync() {
	if w.sync != nil {
		clear(w.sync.admitted)
	}
}

// judgeSyncTarget checks a targeted command against what the server last published.
func (w *World) judgeSyncTarget(cmd command.Command) plugin.Verdict {
	target, ok := cmd.Payload.(targeted)
	if !ok {
		return plugin.Verdict{}
	}

	player, isPlayer := cmd.Sender.Player()

	p := w.sync
	if !p.enabled() || !isPlayer {
		return plugin.Verdict{Outcome: plugin.Rejected, Reason: string(StaleTarget)}
	}

	if reason := p.judge(player, p.isAdmitted(player), target.SyncTarget()); reason != "" {
		return plugin.Verdict{Outcome: plugin.Rejected, Reason: string(reason)}
	}

	return plugin.Verdict{}
}

// emitSync stamps a client event and narrows it to the readers who may see it.
func (w *World) emitSync(e *plugin.Emit) {
	if !w.sync.enabled() {
		return
	}

	w.stampSync(e.Payload)

	if audience := w.syncAudience(e.Payload); audience != nil {
		e.Narrow(audience)
	}
}

// commitSync captures the tick's synced state once, dispatches world_sync delta frames to open
// streams before the tick's client events run, and snapshots subscriber admission for dispatch
// and Settle.
func (w *World) commitSync() {
	p := w.sync
	if !p.enabled() {
		return
	}

	clear(p.admitted)

	if commit := p.capture(w); len(commit) > 0 {
		deltas := p.emptyDeltas()
		p.fold(commit, deltas)

		for slot := range deltas {
			if !deltas[slot].empty() {
				w.sendSync(&p.roster.readers[slot], syncContinues, deltas[slot])
			}
		}
	}

	w.snapshotSyncSubscribers()
}
