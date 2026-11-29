package cardinal

import (
	"math/bits"
	"slices"
	"strings"
	"time"

	syncstate "github.com/argus-labs/world-engine/pkg/cardinal/sync"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"google.golang.org/protobuf/proto"
)

// syncSubscription is one world_sync subscriber snapshot taken at Commit under service.mu.
type syncSubscription struct {
	player     string
	subscriber *streamSubscriber
	generation uint64
}

// snapshotSyncSubscribers reads active subscriptions once under the service lock and caches every
// connected player's admission verdict inside Commit so dispatch and Settle reuse it without
// calling user code per event.
func (w *World) snapshotSyncSubscribers() {
	p := w.sync
	s := w.service

	s.mu.RLock()

	subscribed := p.reconcileList[:0]
	players := p.snapshotPlayers[:0]

	for player, sub := range s.subscribers {
		if sub.ctx.Err() != nil {
			continue
		}

		players = append(players, player)

		if gen, ok := sub.events[syncstate.EventName]; ok {
			subscribed = append(subscribed, syncSubscription{
				player:     player,
				subscriber: sub,
				generation: gen,
			})
		}
	}

	s.mu.RUnlock()

	slices.Sort(players)

	for _, player := range players {
		_ = p.isAdmitted(player)
	}

	p.snapshotPlayers = players[:0]

	slices.SortFunc(subscribed, func(a, b syncSubscription) int { return strings.Compare(a.player, b.player) })
	p.reconcileList = subscribed
}

// reconcileSync runs at Settle, after the tick's client events have dispatched, using the
// subscriptions and cached admission verdicts captured at Commit. It closes departed or revoked
// streams (sending clearing baselines to revoked subscribers) and opens new streams with baselines.
func (w *World) reconcileSync() {
	p := w.sync
	subscribed := p.reconcileList
	p.reconcileList = subscribed[:0]

	want := make(map[string]syncSubscription, len(subscribed))
	revoked := map[string]syncSubscription{}

	for _, c := range subscribed {
		if p.isAdmitted(c.player) {
			want[c.player] = c
		} else {
			revoked[c.player] = c
		}
	}

	same := func(r syncReader, c syncSubscription, ok bool) bool {
		return ok && c.subscriber == r.subscriber && c.generation == r.generation
	}

	for slot := range p.roster.readers {
		if !p.roster.live.has(slot) {
			continue
		}

		r := &p.roster.readers[slot]
		if c, ok := want[r.player]; same(*r, c, ok) {
			continue
		}

		c, ok := revoked[r.player]
		clearView := same(*r, c, ok)

		p.roster.leave(r.player)
		p.roster.live.put(slot, false)

		if clearView {
			r.stream, r.sequence = p.nextStream(), 0
			w.sendSync(r, syncClears, syncDelta{})
		}

		r.subscriber = nil
	}

	for _, c := range subscribed {
		if _, ok := want[c.player]; !ok {
			continue
		}

		if slot, seated := p.roster.slotOf[c.player]; seated && p.roster.live.has(slot) &&
			same(p.roster.readers[slot], c, true) {
			continue
		}

		slot := p.seat(c.player)
		r := &p.roster.readers[slot]
		r.subscriber, r.generation, r.stream, r.sequence = c.subscriber, c.generation, p.nextStream(), 0
		p.roster.live.put(slot, true)
		w.sendSync(r, syncOpens, p.baseline(slot))
	}
}

// settleSync ends the tick's publication: stream opens and closes run after client events, open
// readers due a heartbeat get one, freed slots become reusable, unused policies are dropped, and
// development builds check the derived state.
func (w *World) settleSync() {
	p := w.sync
	if !p.enabled() {
		return
	}

	w.reconcileSync()
	w.heartbeatSync()
	p.roster.release()
	p.sweep()
	p.check()
	clear(p.admitted)
}

// heartbeatMillis is sync.Heartbeat as Open.Heartbeat carries it.
const heartbeatMillis = uint64(syncstate.Heartbeat / time.Millisecond)

// heartbeatSync keeps the promise of sync.Heartbeat once the tick's frames and opens have run: an
// open reader whose last frame is a heartbeat or more old gets an empty delta. A reader that got
// a frame this tick is never due.
func (w *World) heartbeatSync() {
	p := w.sync
	now := w.syncTime()

	for word, open := range p.roster.live {
		for m := open; m != 0; m &= m - 1 {
			r := &p.roster.readers[word<<6+bits.TrailingZeros64(m)]
			if now >= r.clock+heartbeatMillis {
				w.sendSync(r, syncContinues, syncDelta{})
			}
		}
	}
}

// syncTime is the running tick's time in Unix milliseconds: what every frame's Time counts.
func (w *World) syncTime() uint64 {
	return uint64(max(0, w.Timestamp().UnixMilli()))
}

// nextStream numbers a new stream. Numbers are never reused while the world runs, so a delta
// from a stream the reader left never matches the one it holds.
func (p *syncPublisher) nextStream() uint64 {
	p.streams++
	return p.streams
}

// syncStart is how a frame stands to the reader's stream.
type syncStart uint8

const (
	syncContinues syncStart = iota // a delta on the open stream
	syncOpens                      // a baseline for a seated reader, promised a heartbeat
	syncClears                     // a baseline that clears a revoked reader's view: no promise
)

// sendSync numbers and times one frame on the reader's stream and queues it for the reader's
// writer. A baseline opens the stream: it alone says the protocol, the contract, the session and
// the heartbeat, and its Time restarts the stream's clock. A clearing baseline promises no
// heartbeat, since its reader is no longer seated. A delta's Time is what the clock moved since
// the last frame; if the tick's time went back, it is 0 until the time catches up.
func (w *World) sendSync(r *syncReader, start syncStart, d syncDelta) {
	baseline := start != syncContinues

	r.sequence++
	if baseline {
		r.clock = 0
	}

	now := w.syncTime()
	elapsed := now - min(now, r.clock)

	r.clock += elapsed
	if r.subscriber == nil || r.subscriber.ctx.Err() != nil {
		return
	}

	var open []byte

	if baseline {
		var heartbeat uint64
		if start == syncOpens {
			heartbeat = heartbeatMillis
		}

		p := w.sync
		if p.fingerprint == "" {
			fingerprint, err := w.SyncContract().Fingerprint()
			if err != nil {
				panic(err)
			}

			p.fingerprint = fingerprint
		}

		open = syncstate.Encode(syncstate.Open{
			Version: syncstate.ProtocolVersion, Fingerprint: p.fingerprint, Session: w.world.Session(),
			Heartbeat: heartbeat,
		})
	}

	payload := syncstate.AppendFrame(nil, syncstate.RawFrame{
		Open:     open,
		Stream:   r.stream,
		Sequence: r.sequence,
		Time:     elapsed,
		Records:  d.records,
		Patches:  d.patches,
		Removed:  d.removed,
		Access:   d.access,
	})
	evt := &iscv1.Event{Name: syncstate.EventName, Payload: payload}
	// A full queue ends the stream as lagged; the next reconcile closes its slot.
	_ = r.subscriber.enqueue(&cardinalv1.StartEventStreamResponse{Address: w.address, Event: evt}, proto.Size(evt))
}

// emptyDeltas returns an empty delta for every slot. Their lists keep their capacity, and the
// encodings they last held until overwritten, from earlier commits: sendSync copies a delta into
// its frame, so no delta is read after its commit.
func (p *syncPublisher) emptyDeltas() []syncDelta {
	for len(p.deltas) < len(p.roster.readers) {
		p.deltas = append(p.deltas, syncDelta{})
	}

	deltas := p.deltas[:len(p.roster.readers)]
	for i := range deltas {
		d := &deltas[i]
		d.records, d.patches, d.removed, d.access = d.records[:0], d.patches[:0], d.removed[:0], d.access[:0]
	}

	return deltas
}
