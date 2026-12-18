package session

import (
	"cmp"
	"iter"
	"slices"
	"time"

	"github.com/argus-labs/world-engine/world"
)

// RosterState is the persisted state of a [Roster], stored as a private PerWorld var under
// the wire name "session.Roster".
type RosterState struct {
	Members   map[world.Identity]world.Entity
	AwayUntil map[world.Identity]world.TickNum
}

// RosterOption configures [NewRoster].
type RosterOption func(*rosterConfig)

type rosterConfig struct {
	grace          time.Duration
	graceOnRestore bool
}

// WithGrace sets how long a disconnected player's entity stays in the simulation before being
// destroyed. Reconnecting in time reclaims the entity; reconnecting and disconnecting again
// within the same tick during grace refreshes AwayUntil to that tick plus grace. Zero or
// negative means immediate cleanup on disconnect.
func WithGrace(d time.Duration) RosterOption {
	return func(c *rosterConfig) {
		c.grace = d
	}
}

// WithDestroyOnRestore destroys every player entity held in the roster when restoring from a
// snapshot (the default). No client session survives a restart, so starting empty matches fresh
// session arrival.
func WithDestroyOnRestore() RosterOption {
	return func(c *rosterConfig) {
		c.graceOnRestore = false
	}
}

// WithGraceOnRestore keeps live player entities across a snapshot restore for the grace window
// configured by [WithGrace] instead of destroying them immediately: players that were online at
// the snapshot tick enter disconnect grace and reclaim their entity if they reconnect in time.
// If no positive grace is configured, entities are destroyed on restore.
func WithGraceOnRestore() RosterOption {
	return func(c *rosterConfig) {
		c.graceOnRestore = true
	}
}

// Roster manages one temporary entity per connected player identity. Construct it inside a
// [world.Factory] with [NewRoster] and call [Roster.Process] at the start of each tick's Update
// (and optionally Init) before reading player state or handling [PlayerCommand]s.
//
// Attach components and children to the session entity for the lifetime of the connection. Keep
// independently owned characters and items on separate roots.
type Roster struct {
	signals        Signals
	state          world.Var[RosterState]
	grace          time.Duration
	graceOnRestore bool

	// byEntity is the ephemeral reverse index of live entities currently owned by the roster.
	// Maintained across Process, OnRestore, OnReset and OnDestroy so OnDestroy prunes in O(1)
	// and Entity/Players never return a dead entity right after a run reset.
	byEntity  map[world.Entity]world.Identity
	lastTick  world.TickNum
	processed bool
}

// NewRoster registers the session signals ([NewSignals]), the private PerWorld var
// "session.Roster", and lifecycle hooks for restore, reset and entity destruction.
func NewRoster(reg *world.Registry, opts ...RosterOption) *Roster {
	var cfg rosterConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	r := &Roster{
		signals:        NewSignals(reg),
		state:          world.NewVar[RosterState](reg, "session.Roster", world.PerWorld),
		grace:          cfg.grace,
		graceOnRestore: cfg.graceOnRestore,
		byEntity:       make(map[world.Entity]world.Identity),
	}

	reg.OnRestore(r.onRestore)
	reg.OnReset(r.onReset)
	reg.OnDestroy(r.onDestroy)

	return r
}

// Signals returns the [Signals] registered by this roster, allowing game code to also observe
// raw [Connected] and [Disconnected] inputs on the same tick.
func (r *Roster) Signals() Signals {
	return r.signals
}

// Process reconciles run resets, expires timed-out grace windows, and applies this tick's
// [Disconnected] and [Connected] inputs. Calling Process more than once in the same tick is a
// no-op, so calling it in both Init and Update is safe.
func (r *Roster) Process(ctx *world.Context) {
	if r.processed && r.lastTick == ctx.Tick {
		return
	}

	state := r.state.Mut()
	r.reconcileReset(ctx, state)
	r.resolveRestored(ctx, state)
	r.expire(ctx, state)

	closed := r.applyDisconnected(ctx, state)
	r.applyConnected(ctx, state, closed)

	r.lastTick = ctx.Tick
	r.processed = true
}

// Entity returns the player's connected session entity, or zero when the player is offline or in
// disconnect grace.
func (r *Roster) Entity(id world.Identity) world.Entity {
	state := r.state.Get()

	return r.entity(&state, id)
}

// Online reports whether id currently has a live connected session entity.
func (r *Roster) Online(id world.Identity) bool {
	return !r.Entity(id).IsZero()
}

type playerEntry struct {
	id world.Identity
	e  world.Entity
}

// Players yields every currently online (identity, entity) pair in ascending identity order.
// Players in disconnect grace are skipped.
func (r *Roster) Players() iter.Seq2[world.Identity, world.Entity] {
	return func(yield func(world.Identity, world.Entity) bool) {
		state := r.state.Get()
		if len(state.Members) == 0 {
			return
		}

		entries := make([]playerEntry, 0, len(state.Members))
		for id, e := range state.Members {
			if _, away := state.AwayUntil[id]; away {
				continue
			}

			if _, alive := r.byEntity[e]; !alive {
				continue
			}

			entries = append(entries, playerEntry{id: id, e: e})
		}

		slices.SortFunc(entries, func(a, b playerEntry) int {
			return cmp.Compare(a.id, b.id)
		})

		for _, entry := range entries {
			if !yield(entry.id, entry.e) {
				return
			}
		}
	}
}

func (r *Roster) entity(state *RosterState, id world.Identity) world.Entity {
	if _, away := state.AwayUntil[id]; away {
		return 0
	}

	e := state.Members[id]
	if e.IsZero() {
		return 0
	}

	if _, alive := r.byEntity[e]; !alive {
		return 0
	}

	return e
}

func (r *Roster) onRestore(ctx *world.RestoreContext) {
	clear(r.byEntity)

	r.processed = false
	state := r.state.Mut()

	if !r.graceOnRestore || r.grace <= 0 {
		r.destroyAllOnRestore(ctx, state)

		return
	}

	for id, e := range state.Members {
		if !ctx.Entities.Alive(e) {
			delete(state.Members, id)
			delete(state.AwayUntil, id)

			continue
		}

		r.byEntity[e] = id

		if _, away := state.AwayUntil[id]; !away {
			if state.AwayUntil == nil {
				state.AwayUntil = make(map[world.Identity]world.TickNum)
			}

			// Zero deadline marks an entity carried across a restart; Process resolves it to
			// ctx.Plus(r.grace) on the first live tick (real deadlines are always >= 2).
			state.AwayUntil[id] = 0
		}
	}

	for id := range state.AwayUntil {
		if _, exists := state.Members[id]; !exists {
			delete(state.AwayUntil, id)
		}
	}
}

func (r *Roster) destroyAllOnRestore(ctx *world.RestoreContext, state *RosterState) {
	if len(state.Members) == 0 {
		clear(state.AwayUntil)

		return
	}

	live := make([]playerEntry, 0, len(state.Members))
	for id, e := range state.Members {
		if ctx.Entities.Alive(e) {
			live = append(live, playerEntry{id: id, e: e})
		}
	}

	slices.SortFunc(live, func(a, b playerEntry) int {
		return cmp.Compare(a.id, b.id)
	})

	clear(state.Members)
	clear(state.AwayUntil)

	for _, entry := range live {
		ctx.Entities.Destroy(entry.e)
	}
}

func (r *Roster) onReset() {
	clear(r.byEntity)
}

func (r *Roster) onDestroy(e world.Entity) {
	id, ok := r.byEntity[e]
	if !ok {
		return
	}

	delete(r.byEntity, e)

	state := r.state.Mut()
	delete(state.Members, id)
	delete(state.AwayUntil, id)
}

// reconcileReset drops away players and respawns connected players whose entities were wiped by
// a run reset (Context.Reset leaves the PerWorld RosterState intact while destroying all entities).
func (r *Roster) reconcileReset(ctx *world.Context, state *RosterState) {
	if len(state.Members) == 0 {
		return
	}

	var respawn []world.Identity

	for id, e := range state.Members {
		if ctx.Entities.Alive(e) {
			continue
		}

		delete(r.byEntity, e)

		if _, away := state.AwayUntil[id]; away {
			delete(state.Members, id)
			delete(state.AwayUntil, id)

			continue
		}

		respawn = append(respawn, id)
	}

	slices.Sort(respawn)

	for _, id := range respawn {
		e := ctx.Entities.Spawn(id)
		state.Members[id] = e
		r.byEntity[e] = id
	}
}

func (r *Roster) resolveRestored(ctx *world.Context, state *RosterState) {
	if len(state.AwayUntil) == 0 || r.grace <= 0 {
		return
	}

	deadline := ctx.Plus(r.grace)

	for id, until := range state.AwayUntil {
		if until == 0 {
			state.AwayUntil[id] = deadline
		}
	}
}

func (r *Roster) expire(ctx *world.Context, state *RosterState) {
	if len(state.AwayUntil) == 0 {
		return
	}

	var expired []world.Identity

	for id, deadline := range state.AwayUntil {
		if deadline <= ctx.Tick {
			expired = append(expired, id)
		}
	}

	if len(expired) == 0 {
		return
	}

	slices.Sort(expired)

	for _, id := range expired {
		e := state.Members[id]
		delete(r.byEntity, e)
		delete(state.Members, id)
		delete(state.AwayUntil, id)

		if ctx.Entities.Alive(e) {
			ctx.Entities.Destroy(e)
		}
	}
}

func (r *Roster) applyDisconnected(ctx *world.Context, state *RosterState) map[world.Identity]int {
	// Per identity the host alternates open and close. The two inputs have separate queues. A
	// close without a prior live entity consumes an open from this same tick; only the last
	// still-open connection needs an entity.
	var closed map[world.Identity]int

	for left := range r.signals.Disconnected.All(ctx) {
		id := left.Body.Identity
		if e := r.entity(state, id); !e.IsZero() {
			r.disconnectEntity(ctx, state, id, e)

			continue
		}

		if closed == nil {
			closed = make(map[world.Identity]int)
		}

		closed[id]++
	}

	return closed
}

func (r *Roster) disconnectEntity(ctx *world.Context, state *RosterState, id world.Identity, e world.Entity) {
	if r.grace > 0 {
		if state.AwayUntil == nil {
			state.AwayUntil = make(map[world.Identity]world.TickNum)
		}

		state.AwayUntil[id] = ctx.Plus(r.grace)

		return
	}

	delete(r.byEntity, e)
	delete(state.Members, id)

	if ctx.Entities.Alive(e) {
		ctx.Entities.Destroy(e)
	}
}

func (r *Roster) applyConnected(ctx *world.Context, state *RosterState, closed map[world.Identity]int) {
	for joined := range r.signals.Connected.All(ctx) {
		id := joined.Body.Identity
		if closed[id] > 0 {
			closed[id]--

			// Reconnecting and disconnecting within one tick during grace refreshes the deadline.
			if r.grace > 0 {
				if _, away := state.AwayUntil[id]; away {
					state.AwayUntil[id] = ctx.Plus(r.grace)
				}
			}

			continue
		}

		delete(state.AwayUntil, id)

		if _, exists := state.Members[id]; !exists {
			if state.Members == nil {
				state.Members = make(map[world.Identity]world.Entity)
			}

			e := ctx.Entities.Spawn(id)
			state.Members[id] = e
			r.byEntity[e] = id
		}
	}
}

// PlayerCommand handles player commands whose sender must have a live connected entity in a
// [Roster]. Create one with [NewPlayerCommand] inside a [world.Factory]. Use [world.NewCommand]
// directly for commands that can run without a player entity.
type PlayerCommand[T any] struct {
	cmd    world.Command[T]
	roster *Roster
}

// NewPlayerCommand registers a player command under name and binds it to roster.
func NewPlayerCommand[T any](reg *world.Registry, roster *Roster, name string) PlayerCommand[T] {
	return PlayerCommand[T]{
		cmd:    world.NewCommand[T](reg, name),
		roster: roster,
	}
}

// All yields each command of this tick whose sender currently has a live connected entity in
// the roster, paired with that entity. Commands from senders without a connected entity are
// rejected with "session ended" and skipped.
func (c PlayerCommand[T]) All(ctx *world.Context) iter.Seq2[world.Entity, world.Cmd[T]] {
	return func(yield func(world.Entity, world.Cmd[T]) bool) {
		for cmd := range c.cmd.All(ctx) {
			var player world.Entity
			if c.roster != nil {
				player = c.roster.Entity(cmd.Sender)
			}

			if player.IsZero() {
				cmd.Reject("session ended")

				continue
			}

			if !yield(player, cmd) {
				return
			}
		}
	}
}
