package replica_test

import (
	"compress/gzip"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica/internal/rampagesim"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	microv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/micro/v1"
)

// tracesEnv names the directory holding M0 experiment 2's recorded traces: coop4.trace.gz,
// long4.trace.gz and dense4.trace.gz.
const tracesEnv = "REPLICA_M0E2_TRACES"

// The records of a trace, as experiment 2's recorder wrote them (gob matches fields by name).
type (
	traceEvent struct {
		To      string
		Name    string
		Payload []byte
	}
	traceChange struct {
		Entity  uint64
		Comp    string
		Op      uint8 // 1 insert, 2 update, 3 delete
		Payload []byte
	}
	traceTick struct {
		Tick     uint64
		ClockMs  int64
		Phase    string
		Players  map[string]uint64
		Entities int
		Events   []traceEvent
		Changes  []traceChange
	}
)

const (
	opInsert uint8 = 1
	opDelete uint8 = 3

	// connectEnvelope is the Connect streaming prefix of every stream message: a flag byte and
	// four length bytes. Today's events and the frames of the new design both pay it.
	connectEnvelope = 5
	traceTickRate   = 20.0
	// tailFrom is where the mob-heavy tail of the dense trace starts.
	tailFrom = 900
)

// What experiment 2 measured, in bytes per second per client: today's sync, its model of every
// public table at 20 Hz (variant a), and its model of the matched rates (variant c).
type m0Numbers struct{ baseline, every, matched float64 }

func m0Reference() map[string]m0Numbers {
	return map[string]m0Numbers{
		"coop4":       {46528, 30577, 14138},
		"long4":       {41367, 18902, 11262},
		"dense4":      {91666, 144189, 43515},
		"dense4-tail": {141795, 268084, 75433},
	}
}

// notSubscribed are events the shipped client never subscribes to: the shard does not send them
// today, so they are in no baseline, and they are not sent here either.
func notSubscribed(name string) bool {
	switch name {
	case "swarm_budget_update", "difficulty_applied", "swarm_phase_changed", "pet_position_batch",
		"pet_spawned", "trail_sync", "afk_warning":
		return true
	}

	return false
}

// stateEvent reports whether one of today's events carries nothing but state the public tables
// hold. Row replication replaces these; every other event stays an event.
func stateEvent(name string) bool {
	switch name {
	case "player_position_update", "enemy_position_batch", "projectile_position_batch", "projectile_spawned",
		"enemy_spawn", "coop_pacing_state_update", "tower_entities", "boss_sync":
		return true
	}

	return false
}

// spawnField names, for the events that announce a new entity, the payload field holding its ID.
// Cardinal v0.22 hands a destroyed entity's ID to the next entity created, without a generation;
// these events are how the replay tells a new entity from an old one whose rows changed.
func spawnField(name string) (string, bool) {
	switch name {
	case "projectile_spawned", "collectable_spawn", "boss_spawn":
		return "EntityID", true
	case "enemy_spawn":
		return "EnemyID", true
	}

	return "", false
}

func loadTrace(t *testing.T, path string) []traceTick {
	t.Helper()

	f, err := os.Open(path)
	require.NoError(t, err)

	defer f.Close()

	gz, err := gzip.NewReader(f)
	require.NoError(t, err)

	var (
		ticks []traceTick
		dec   = gob.NewDecoder(gz)
	)

	for {
		var tick traceTick
		if err := dec.Decode(&tick); errors.Is(err, io.EOF) {
			return ticks
		} else if err != nil {
			require.NoError(t, err)
		}

		ticks = append(ticks, tick)
	}
}

// todayWireSize is what one event costs on a client's stream today: the StartEventStreamResponse
// the shard publishes, with the shard's address and the MessagePack payload, plus the Connect
// prefix. It is experiment 2's measure, computed with the same generated messages.
func todayWireSize(name string, payload []byte) int {
	return proto.Size(&cardinalv1.StartEventStreamResponse{
		Address: &microv1.ServiceAddress{Project: "rampage", ServiceId: "gameplay-1"},
		Event:   &iscv1.Event{Name: name, Payload: payload},
	}) + connectEnvelope
}

// window is a range of trace ticks and what one variant sent in it.
type window struct {
	label    string
	from, to uint64
	// total is the bytes sent to each client, Connect prefix included. The other sums are of the
	// first client's frames, by what the bytes are.
	total              []int
	rows, events, rest int
	peak               int
}

func (w *window) secs() float64 { return float64(w.to-w.from) / traceTickRate }

// perClient is the mean over the clients, in bytes per second.
func (w *window) perClient() float64 {
	sum := 0
	for _, n := range w.total {
		sum += n
	}

	return float64(sum) / float64(len(w.total)) / w.secs()
}

// todayBaseline is what the shard sends one client today in a window, in bytes per second: every
// event the client subscribes to, an event addressed to one player counted for that player only.
func todayBaseline(ticks []traceTick, w *window, clients int) float64 {
	total := 0.0

	for i := range ticks {
		if ticks[i].Tick < w.from || ticks[i].Tick >= w.to {
			continue
		}

		for _, e := range ticks[i].Events {
			if notSubscribed(e.Name) {
				continue
			}

			share := 1.0
			if e.To != "" {
				share = 1 / float64(clients)
			}

			total += share * float64(todayWireSize(e.Name, e.Payload))
		}
	}

	return total / w.secs()
}

// TestBandwidthAgainstM0E2 replays M0 experiment 2's recorded Rampage matches through a real
// shard and the real builder, and compares what four clients are sent with what the shard sends
// them today. It needs the traces, which are large and live outside the repository:
//
//	REPLICA_M0E2_TRACES=<dir> go test -run TestBandwidthAgainstM0E2 -v ./pkg/next/cardinal/replica
//
// Three things are checked, each a condition of reading the next:
//
//   - the baseline computed here from the trace is the one the experiment reported, to the byte
//     per second, so the trace is read as the experiment read it;
//   - every table at 20 Hz lands near the experiment's model of it (variant a), so the replay
//     feeds the shard the rows the experiment counted;
//   - at the matched rates, a client is sent no more than today on the mob-heavy trace and on
//     its tail. This is the gate.
func TestBandwidthAgainstM0E2(t *testing.T) {
	dir := os.Getenv(tracesEnv)
	if dir == "" {
		t.Skipf("set %s to the directory of M0 experiment 2's traces", tracesEnv)
	}

	var out strings.Builder

	fmt.Fprintf(&out, "\nbytes per second per client (mean of 4 clients; Connect prefix included)\n\n")
	fmt.Fprintf(&out, "| window | baseline today | 20 Hz | vs baseline | M0 a | matched | vs baseline | M0 c |\n")
	fmt.Fprintf(&out, "|---|---:|---:|---:|---:|---:|---:|---:|\n")

	var detail strings.Builder

	for _, name := range []string{"coop4", "long4", "dense4"} {
		ticks := loadTrace(t, filepath.Join(dir, name+".trace.gz"))
		require.NotEmpty(t, ticks)

		from := slices.IndexFunc(ticks, func(tick traceTick) bool { return tick.Phase == "running" })
		require.GreaterOrEqual(t, from, 0)

		last := ticks[len(ticks)-1].Tick + 1
		labels := []string{name}

		if name == "dense4" {
			labels = append(labels, "dense4-tail")
		}

		windows := func() []*window {
			ws := []*window{{label: name, from: ticks[from].Tick, to: last}}
			if name == "dense4" {
				ws = append(ws, &window{label: "dense4-tail", from: tailFrom, to: last})
			}

			return ws
		}

		every, matched := windows(), windows()
		runReplay(t, ticks, false, every)
		runReplay(t, ticks, true, matched)

		for i, label := range labels {
			ref := m0Reference()[label]
			base := todayBaseline(ticks, every[i], len(ticks[len(ticks)-1].Players))
			all, match := every[i].perClient(), matched[i].perClient()

			fmt.Fprintf(&out, "| %s | %.0f | %.0f | %.2fx | %.0f | %.0f | %.2fx | %.0f |\n",
				label, base, all, all/base, ref.every, match, match/base, ref.matched)

			for _, w := range []*window{every[i], matched[i]} {
				kind := "20 Hz"
				if w == matched[i] {
					kind = "matched"
				}

				fmt.Fprintf(&detail, "| %s %s | %.0f | %.0f | %.0f | %d | %.0f..%.0f |\n", label, kind,
					float64(w.rows)/w.secs(), float64(w.events)/w.secs(), float64(w.rest)/w.secs(), w.peak,
					float64(slices.Min(w.total))/w.secs(), float64(slices.Max(w.total))/w.secs())
			}

			assert.InDelta(t, ref.baseline, base, 0.5, "%s: not the baseline M0 experiment 2 reported", label)
			assert.InEpsilon(t, ref.every, all, 0.15, "%s: 20 Hz is far from the experiment's model of it", label)

			if strings.HasPrefix(label, "dense4") {
				assert.LessOrEqual(t, match, base, "%s: matched rates send more than today's sync", label)
			}
		}
	}

	fmt.Fprintf(&out, "\nfirst client's frames by content, in bytes per second; its largest frame, in bytes;\n")
	fmt.Fprintf(&out, "least and most over the clients\n\n")
	fmt.Fprintf(&out, "| window, variant | rows | events | tick number and prefix | peak frame | clients |\n")
	fmt.Fprintf(&out, "|---|---:|---:|---:|---:|---:|\n")
	t.Log(out.String() + detail.String())
}

// replay feeds a trace to a shard of the fixture, tick by tick.
type replay struct {
	*sim

	matched bool
	// slot maps a trace entity to its slot in the feed; next is the first slot never used.
	slot map[uint64]int
	next int
	// comps counts the components, public or not, of every live trace entity.
	comps map[uint64]int
	// raw holds the current payload of every public source component, and cur the row last fed.
	raw map[uint64]map[string][]byte
	cur map[rowKey]any
	// What decides how often an entity's movement rows are sent at the matched rates.
	tag       map[uint64]string
	boss      map[uint64]bool
	moveType  map[uint64]string
	chargeEnd map[uint64]int64
	// viewer maps a player's name to its index; broadcast and targeted number the passthrough
	// event types by event name.
	viewer    map[string]uint32
	broadcast map[string]int
	targeted  map[string]int
}

type rowKey struct {
	entity uint64
	table  rampagesim.Table
}

// source describes one public table: the component its rows come from and whether it is a
// movement table.
type source struct {
	table    rampagesim.Table
	comp     string
	movement bool
}

func sources() []source {
	return []source{
		{rampagesim.TableTransform, "transform_2d", true},
		{rampagesim.TableVelocity, "velocity_2d", true},
		{rampagesim.TableAltitude, "altitude", true},
		{rampagesim.TableEnemyFacing, "enemy_stuck_state", true},
		{rampagesim.TablePlayerInputAck, "playerinput", false},
		{rampagesim.TablePlayerTag, "playertag", false},
		{rampagesim.TableEnemyTag, "enemytag", false},
		{rampagesim.TableHealth, "health", false},
		{rampagesim.TableProjectile, "projectile_state", false},
		{rampagesim.TableProjectileKind, "projectile_config", false},
		{rampagesim.TableCoopPacing, "coop_pacing_state", false},
	}
}

func sourceOf(comp string) (source, bool) {
	for _, s := range sources() {
		if s.comp == comp {
			return s, true
		}
	}

	return source{}, false
}

// lead is how far the shard's tick numbers run ahead of the trace's: a multiple of every
// SyncEvery in play, so that a table flushes on the trace ticks its n divides, as in the
// experiment's model. A shard's first tick is tick 1, and a trace's is tick 0.
const lead = 20

// runReplay replays a trace at one variant and adds what each client is sent to the windows.
func runReplay(t *testing.T, ticks []traceTick, matched bool, windows []*window) {
	t.Helper()

	var cfg rampagesim.Config
	if matched {
		cfg = rampagesim.Config{Movement: 4, Pacing: 20}
	}

	r := &replay{
		sim: newSim(t, cfg), matched: matched,
		slot: map[uint64]int{}, comps: map[uint64]int{}, raw: map[uint64]map[string][]byte{}, cur: map[rowKey]any{},
		tag: map[uint64]string{}, boss: map[uint64]bool{}, moveType: map[uint64]string{}, chargeEnd: map[uint64]int64{},
		viewer: map[string]uint32{}, broadcast: map[string]int{}, targeted: map[string]int{},
	}

	players := slices.Sorted(maps.Keys(ticks[len(ticks)-1].Players))
	for i, name := range players {
		r.viewer[name] = uint32(i)
	}

	for range lead - 1 {
		r.tick()
	}

	ids := make([]replica.SessionID, len(players))
	mirrors := make([]*replica.Mirror, len(players))

	for i := range players {
		ids[i], mirrors[i] = r.join(rampagesim.Viewer(uint32(i)))
	}

	for _, w := range windows {
		w.total = make([]int, len(players))
	}

	for i := range ticks {
		r.feedTick(&ticks[i])

		result := r.tick()
		require.Equal(t, ticks[i].Tick+lead, uint64(result.Tick))

		frames, err := r.builder.Build(result)
		require.NoError(t, err)
		require.Len(t, frames, len(players))

		for c, id := range ids {
			msg := frameBytes(t, frames, id)
			require.NoError(t, mirrors[c].Apply(msg))

			for _, w := range windows {
				if ticks[i].Tick >= w.from && ticks[i].Tick < w.to {
					w.add(t, c, msg)
				}
			}
		}
	}

	// Run on to a tick every table flushes on: each client then holds all it may see.
	for uint64(r.shard.TickNum())%lead != 0 {
		frames, err := r.builder.Build(r.tick())
		require.NoError(t, err)

		for c, id := range ids {
			require.NoError(t, mirrors[c].Apply(frameBytes(t, frames, id)))
		}
	}

	for c := range players {
		r.requireMirror(rampagesim.Viewer(uint32(c)), mirrors[c])
	}
}

// add counts one frame of client c.
func (w *window) add(t *testing.T, c int, msg []byte) {
	t.Helper()

	w.total[c] += len(msg) + connectEnvelope
	if c != 0 {
		return
	}

	w.peak = max(w.peak, len(msg)+connectEnvelope)

	// ServerMessage{tick = 3}, then the sections of the TickFrame by field number.
	num, typ, n := protowire.ConsumeTag(msg)
	require.Equal(t, protowire.Number(3), num)
	require.Equal(t, protowire.BytesType, typ)

	frame, m := protowire.ConsumeBytes(msg[n:])
	require.Equal(t, len(msg), n+m, "a tick message is one TickFrame")

	rows, events := 0, 0

	for len(frame) > 0 {
		section, kind, head := protowire.ConsumeTag(frame)
		require.Positive(t, head)

		size := head + protowire.ConsumeFieldValue(section, kind, frame[head:])
		require.Greater(t, size, head)

		switch int(section) {
		case 2, 5: // upserts, deletes
			rows += size
		case 4:
			events += size
		}

		frame = frame[size:]
	}

	w.rows += rows
	w.events += events
	w.rest += len(msg) + connectEnvelope - rows - events
}

// feedTick turns one tick of the trace into the feed of the shard's next tick. It follows the
// row stream of experiment 2's analyzer: a public row is fed when its projected value differs
// from the one last fed, and an entity ID that a spawn event names while another entity holds it
// becomes a new entity, the old one's rows deleted and its own all inserted.
func (r *replay) feedTick(tick *traceTick) {
	reused := r.reusedIDs(tick)

	for _, c := range tick.Changes {
		r.track(c)
	}

	for _, id := range reused {
		if slot, ok := r.slot[id]; ok {
			r.feed.Destroys = append(r.feed.Destroys, slot)
			delete(r.slot, id)
		}

		for _, s := range sources() {
			delete(r.cur, rowKey{id, s.table})
		}
	}

	for _, c := range tick.Changes {
		s, public := sourceOf(c.Comp)
		if !public {
			continue
		}

		if c.Op != opDelete {
			r.set(s, c.Entity, c.Payload)
		} else if _, held := r.cur[rowKey{c.Entity, s.table}]; held {
			delete(r.cur, rowKey{c.Entity, s.table})
			r.feed.Deletes = append(r.feed.Deletes, rampagesim.Mark{Slot: r.slot[c.Entity], Table: s.table})
		}
	}

	// The rows of a new entity whose value happens to be the old entity's.
	for _, id := range reused {
		for _, s := range sources() {
			if payload, present := r.raw[id][s.comp]; present {
				r.set(s, id, payload)
			}
		}
	}

	if r.matched {
		r.urgentEnemies(tick.Tick)
	}

	r.events(tick)
	r.slots(r.next)
}

// reusedIDs returns the IDs this tick's spawn events name that belonged to another entity when
// the tick started.
func (r *replay) reusedIDs(tick *traceTick) []uint64 {
	var reused []uint64

	for _, e := range tick.Events {
		field, ok := spawnField(e.Name)
		if !ok {
			continue
		}

		payload := decodeNode(r.tb, e.Payload)
		at := slices.Index(payload.keys, field)
		require.GreaterOrEqual(r.tb, at, 0, "%s has no %s", e.Name, field)
		require.Equal(r.tb, kindInt, payload.items[at].kind)

		if id := uint64(payload.items[at].i); r.comps[id] > 0 {
			reused = append(reused, id)
		}
	}

	return reused
}

// track keeps what the replay knows of every trace entity besides its public rows.
func (r *replay) track(c traceChange) {
	switch c.Op {
	case opInsert:
		r.comps[c.Entity]++
	case opDelete:
		if r.comps[c.Entity]--; r.comps[c.Entity] == 0 {
			delete(r.comps, c.Entity)
		}
	}

	if _, public := sourceOf(c.Comp); public {
		if c.Op == opDelete {
			delete(r.raw[c.Entity], c.Comp)
		} else {
			if r.raw[c.Entity] == nil {
				r.raw[c.Entity] = map[string][]byte{}
			}

			r.raw[c.Entity][c.Comp] = c.Payload
		}
	}

	switch c.Comp {
	case "playertag", "projectile_state":
		if c.Op == opDelete {
			delete(r.tag, c.Entity)
		} else {
			r.tag[c.Entity] = c.Comp
		}
	case "enemytag":
		if c.Op == opDelete {
			delete(r.tag, c.Entity)
			delete(r.boss, c.Entity)

			return
		}

		var tag rampagesim.EnemyTag
		require.NoError(r.tb, msgpack.Unmarshal(c.Payload, &tag))

		r.tag[c.Entity], r.boss[c.Entity] = c.Comp, tag.IsBoss
	case "enemy_stats":
		if c.Op == opDelete {
			delete(r.moveType, c.Entity)
			delete(r.chargeEnd, c.Entity)

			return
		}

		var stats struct {
			MovementType  string
			ChargeEndTick int64
		}
		require.NoError(r.tb, msgpack.Unmarshal(c.Payload, &stats))

		r.moveType[c.Entity], r.chargeEnd[c.Entity] = stats.MovementType, stats.ChargeEndTick
	}
}

// slow reports whether an entity's movement rows wait for the flush at the matched rates: today's
// sync sends enemies at 5 Hz, and players, projectiles, bosses and everything else at 20 Hz.
func (r *replay) slow(id uint64) bool {
	return r.tag[id] == "enemytag" && !r.boss[id]
}

// slotOf returns the slot of a trace entity, spawning its entity when it has none.
func (r *replay) slotOf(id uint64) int {
	slot, ok := r.slot[id]
	if !ok {
		slot = r.next
		r.next++
		r.slot[id] = slot
		r.feed.Spawns = append(r.feed.Spawns, rampagesim.Spawn{Slot: slot})
	}

	return slot
}

// ref is the entity a field of a public row names. A trace names entities by their old IDs; any
// entity that is not zero costs the same on the wire.
func ref(e cardinal.Entity) cardinal.Entity {
	if e == 0 {
		return 0
	}

	return e<<32 | 1
}

// set feeds a public row if its value is not the one last fed.
func (r *replay) set(s source, id uint64, payload []byte) {
	f := r.feed

	switch s.table {
	case rampagesim.TableTransform:
		feedRow(r, s, id, payload, &f.Transform, nil)
	case rampagesim.TableVelocity:
		feedRow(r, s, id, payload, &f.Velocity, nil)
	case rampagesim.TableAltitude:
		feedRow(r, s, id, payload, &f.Altitude, nil)
	case rampagesim.TableEnemyFacing:
		feedRow(r, s, id, payload, &f.EnemyFacing, nil)
	case rampagesim.TablePlayerInputAck:
		feedRow(r, s, id, payload, &f.PlayerInputAck, nil)
	case rampagesim.TablePlayerTag:
		feedRow(r, s, id, payload, &f.PlayerTag, nil)
	case rampagesim.TableEnemyTag:
		feedRow(r, s, id, payload, &f.EnemyTag, nil)
	case rampagesim.TableHealth:
		feedRow(r, s, id, payload, &f.Health, nil)
	case rampagesim.TableProjectile:
		feedRow(r, s, id, payload, &f.Projectile, func(v *rampagesim.Projectile) {
			v.OwnerEntityID = ref(v.OwnerEntityID)
		})
	case rampagesim.TableProjectileKind:
		feedRow(r, s, id, payload, &f.ProjectileKind, nil)
	case rampagesim.TableCoopPacing:
		feedRow(r, s, id, payload, &f.CoopPacing, func(v *rampagesim.CoopPacing) {
			v.FeaturedEnemyID = ref(v.FeaturedEnemyID)
		})
	case rampagesim.TableCooldowns, rampagesim.TableBrain:
		r.tb.Fatalf("table %d has no source in a trace", s.table)
	}
}

// feedRow decodes a component into the table's row, which keeps the fields the two share, and
// feeds it unless it is the row last fed.
func feedRow[T comparable](
	r *replay, s source, id uint64, payload []byte, list *[]rampagesim.Set[T], fix func(*T),
) {
	var row T
	require.NoError(r.tb, msgpack.Unmarshal(payload, &row))

	if fix != nil {
		fix(&row)
	}

	key := rowKey{id, s.table}
	if last, held := r.cur[key]; held && last == any(row) {
		return
	}

	r.cur[key] = row
	slot := r.slotOf(id)
	*list = append(*list, rampagesim.Set[T]{Slot: slot, Value: row})

	// At the matched rates only the enemies' movement rows wait for a flush.
	if r.matched && s.movement && !r.slow(id) {
		r.feed.Urgent = append(r.feed.Urgent, rampagesim.Mark{Slot: slot, Table: s.table})
	}
}

// urgentEnemies marks the movement rows of the enemies today's sync sends every tick: those in a
// line charge, and those whose charge ends this tick.
func (r *replay) urgentEnemies(tick uint64) {
	for id, kind := range r.moveType {
		if end := r.chargeEnd[id]; kind != "chargeLine" && (end <= 0 || uint64(end) != tick) {
			continue
		}

		if !r.slow(id) {
			continue
		}

		for _, s := range sources() {
			if _, held := r.cur[rowKey{id, s.table}]; held && s.movement {
				r.feed.Urgent = append(r.feed.Urgent, rampagesim.Mark{Slot: r.slot[id], Table: s.table})
			}
		}
	}
}

// events feeds the events that stay events: each as the passthrough type of its name, with the
// protobuf encoding of its payload as the experiment modelled it.
func (r *replay) events(tick *traceTick) {
	for _, e := range tick.Events {
		if stateEvent(e.Name) || notSubscribed(e.Name) {
			continue
		}

		body := appendPayload(nil, decodeNode(r.tb, e.Payload))

		if e.To == "" {
			if _, ok := r.broadcast[e.Name]; !ok {
				r.broadcast[e.Name] = len(r.broadcast)
				require.LessOrEqual(r.tb, len(r.broadcast), rampagesim.Broadcasts)
			}

			r.feed.Events = append(r.feed.Events, rampagesim.Passed{Type: r.broadcast[e.Name], Body: body})

			continue
		}

		if _, ok := r.targeted[e.Name]; !ok {
			r.targeted[e.Name] = len(r.targeted)
			require.LessOrEqual(r.tb, len(r.targeted), rampagesim.Targets)
		}

		dst, known := r.viewer[e.To]
		require.True(r.tb, known, "an event to %q, who is no player", e.To)

		r.feed.Events = append(r.feed.Events, rampagesim.Passed{
			Type: r.targeted[e.Name], Targeted: true, Dst: dst, Body: body,
		})
	}
}

// The rest of the file encodes an event's MessagePack payload as protobuf, by the rules of
// experiment 2's analyzer, so that an event costs here what the experiment said it would: a
// struct is a message with its fields numbered in order, float64 is fixed64, float32 is fixed32,
// integers are varints (zigzag when negative), an integer field named like an entity reference
// is fixed64, arrays of numbers are packed, and a zero value is not written.

type nodeKind uint8

const (
	kindNil nodeKind = iota
	kindBool
	kindInt
	kindUint // above the range of int64
	kindFloat32
	kindFloat64
	kindString
	kindArray
	kindMap
)

// node is a MessagePack value. A map keeps the order of its keys: a struct's fields are numbered
// in it.
type node struct {
	kind    nodeKind
	b       bool
	i       int64
	u       uint64
	f       float64
	s       string
	items   []*node
	keys    []string
	strKeys bool
}

func decodeNode(tb testing.TB, payload []byte) *node {
	tb.Helper()

	n, rest := parseNode(tb, payload)
	require.Empty(tb, rest)

	return n
}

// parseNode reads one MessagePack value off the front of b. It reads the encoding itself, and
// not through a decoder, because the width a number was written in decides its protobuf type.
func parseNode(tb testing.TB, b []byte) (*node, []byte) {
	tb.Helper()
	require.NotEmpty(tb, b)

	c, b := b[0], b[1:]

	switch {
	case c <= 0x7f:
		return &node{kind: kindInt, i: int64(c)}, b
	case c >= 0xe0:
		return &node{kind: kindInt, i: int64(int8(c))}, b
	case c >= 0x80 && c <= 0x8f:
		return parseMap(tb, b, int(c&0x0f))
	case c >= 0x90 && c <= 0x9f:
		return parseArray(tb, b, int(c&0x0f))
	case c >= 0xa0 && c <= 0xbf:
		return parseString(b, int(c&0x1f))
	}

	switch c {
	case 0xc0:
		return &node{kind: kindNil}, b
	case 0xc2, 0xc3:
		return &node{kind: kindBool, b: c == 0xc3}, b
	case 0xc4, 0xd9:
		return parseString(b[1:], int(b[0]))
	case 0xc5, 0xda:
		return parseString(b[2:], int(be(b, 2)))
	case 0xc6, 0xdb:
		return parseString(b[4:], int(be(b, 4)))
	case 0xca:
		return &node{kind: kindFloat32, f: float64(math.Float32frombits(uint32(be(b, 4))))}, b[4:]
	case 0xcb:
		return &node{kind: kindFloat64, f: math.Float64frombits(be(b, 8))}, b[8:]
	case 0xcc:
		return &node{kind: kindInt, i: int64(b[0])}, b[1:]
	case 0xcd:
		return &node{kind: kindInt, i: int64(be(b, 2))}, b[2:]
	case 0xce:
		return &node{kind: kindInt, i: int64(be(b, 4))}, b[4:]
	case 0xcf:
		if v := be(b, 8); v > math.MaxInt64 {
			return &node{kind: kindUint, u: v}, b[8:]
		}

		return &node{kind: kindInt, i: int64(be(b, 8))}, b[8:]
	case 0xd0:
		return &node{kind: kindInt, i: int64(int8(b[0]))}, b[1:]
	case 0xd1:
		return &node{kind: kindInt, i: int64(int16(be(b, 2)))}, b[2:]
	case 0xd2:
		return &node{kind: kindInt, i: int64(int32(be(b, 4)))}, b[4:]
	case 0xd3:
		return &node{kind: kindInt, i: int64(be(b, 8))}, b[8:]
	case 0xdc:
		return parseArray(tb, b[2:], int(be(b, 2)))
	case 0xdd:
		return parseArray(tb, b[4:], int(be(b, 4)))
	case 0xde:
		return parseMap(tb, b[2:], int(be(b, 2)))
	case 0xdf:
		return parseMap(tb, b[4:], int(be(b, 4)))
	}

	tb.Fatalf("MessagePack code %#x is in no payload the experiment recorded", c)

	return nil, nil
}

// be reads an n-byte big-endian number.
func be(b []byte, n int) uint64 {
	var v uint64
	for _, c := range b[:n] {
		v = v<<8 | uint64(c)
	}

	return v
}

func parseString(b []byte, n int) (*node, []byte) {
	return &node{kind: kindString, s: string(b[:n])}, b[n:]
}

func parseArray(tb testing.TB, b []byte, n int) (*node, []byte) {
	tb.Helper()

	out := &node{kind: kindArray}

	for range n {
		var item *node

		item, b = parseNode(tb, b)
		out.items = append(out.items, item)
	}

	return out, b
}

func parseMap(tb testing.TB, b []byte, n int) (*node, []byte) {
	tb.Helper()

	out := &node{kind: kindMap, strKeys: true}

	for range n {
		var key, value *node

		key, b = parseNode(tb, b)
		value, b = parseNode(tb, b)

		if key.kind == kindString {
			out.keys = append(out.keys, key.s)
		} else {
			require.Equal(tb, kindInt, key.kind, "a map key that is neither a string nor an integer")

			out.strKeys = false
			out.keys = append(out.keys, strconv.FormatInt(key.i, 10))
		}

		out.items = append(out.items, value)
	}

	return out, b
}

// entityField reports whether a field's name is one Rampage gives a field holding an entity ID.
func entityField(name string) bool {
	name = strings.ToLower(name)

	for _, suffix := range []string{"entity", "entityid", "enemyid", "entitytofollow", "targetid"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}

	return false
}

func (n *node) scalar() bool {
	return n.kind == kindBool || n.kind == kindInt || n.kind == kindUint ||
		n.kind == kindFloat32 || n.kind == kindFloat64
}

// appendScalar appends a number's value without a tag. It returns the wire type and whether the
// value is zero.
func appendScalar(b []byte, n *node, name string) ([]byte, protowire.Type, bool) {
	switch n.kind {
	case kindBool:
		if n.b {
			return protowire.AppendVarint(b, 1), protowire.VarintType, false
		}

		return protowire.AppendVarint(b, 0), protowire.VarintType, true
	case kindUint:
		return protowire.AppendVarint(b, n.u), protowire.VarintType, false
	case kindInt:
		if entityField(name) {
			return protowire.AppendFixed64(b, uint64(n.i)), protowire.Fixed64Type, n.i == 0
		}

		if n.i < 0 {
			return protowire.AppendVarint(b, protowire.EncodeZigZag(n.i)), protowire.VarintType, false
		}

		return protowire.AppendVarint(b, uint64(n.i)), protowire.VarintType, n.i == 0
	case kindFloat32:
		zero := n.f == 0 && !math.Signbit(n.f)
		return protowire.AppendFixed32(b, math.Float32bits(float32(n.f))), protowire.Fixed32Type, zero
	case kindFloat64:
		zero := n.f == 0 && !math.Signbit(n.f)
		return protowire.AppendFixed64(b, math.Float64bits(n.f)), protowire.Fixed64Type, zero
	case kindNil, kindString, kindArray, kindMap:
	}

	panic("appendScalar: not a number")
}

// appendPayload appends a value as the body of a protobuf message.
func appendPayload(b []byte, n *node) []byte {
	if n.kind != kindMap {
		return appendField(b, 1, "value", n)
	}

	if !n.strKeys {
		// A Go map: one entry message per key.
		for i, value := range n.items {
			entry := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), n.keys[i])
			entry = appendField(entry, 2, "", value)
			b = protowire.AppendBytes(protowire.AppendTag(b, 1, protowire.BytesType), entry)
		}

		return b
	}

	for i, value := range n.items {
		b = appendField(b, i+1, n.keys[i], value)
	}

	return b
}

// appendField appends one field with its tag, or nothing when the value is zero.
func appendField(b []byte, number int, name string, n *node) []byte {
	num := protowire.Number(number)

	switch n.kind {
	case kindNil:
		return b
	case kindBool, kindInt, kindUint, kindFloat32, kindFloat64:
		value, typ, zero := appendScalar(nil, n, name)
		if zero {
			return b
		}

		return append(protowire.AppendTag(b, num, typ), value...)
	case kindString:
		if n.s == "" {
			return b
		}

		return protowire.AppendString(protowire.AppendTag(b, num, protowire.BytesType), n.s)
	case kindMap:
		body := appendPayload(nil, n)
		if len(body) == 0 {
			return b
		}

		return protowire.AppendBytes(protowire.AppendTag(b, num, protowire.BytesType), body)
	case kindArray:
		return appendArray(b, num, name, n)
	}

	panic("appendField: unknown kind")
}

func appendArray(b []byte, num protowire.Number, name string, n *node) []byte {
	if len(n.items) == 0 {
		return b
	}

	if !slices.ContainsFunc(n.items, func(item *node) bool { return !item.scalar() }) {
		var packed []byte
		for _, item := range n.items {
			packed, _, _ = appendScalar(packed, item, name)
		}

		return protowire.AppendBytes(protowire.AppendTag(b, num, protowire.BytesType), packed)
	}

	for _, item := range n.items {
		b = protowire.AppendTag(b, num, protowire.BytesType)

		switch item.kind {
		case kindString:
			b = protowire.AppendString(b, item.s)
		case kindNil:
			b = protowire.AppendVarint(b, 0)
		case kindBool, kindInt, kindUint, kindFloat32, kindFloat64, kindArray, kindMap:
			b = protowire.AppendBytes(b, appendPayload(nil, item))
		}
	}

	return b
}
