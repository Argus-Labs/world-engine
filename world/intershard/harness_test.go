package intershard_test

import (
	"context"
	"errors"
	"net"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/snapshot"
	"github.com/argus-labs/world-engine/world/wire"
)

// waitLimit is how long a test waits for something the broker or a goroutine has to do. The
// machine these tests share is often loaded, so it is generous; nothing waits this long when
// things work.
const waitLimit = 90 * time.Second

// ---------------------------------------------------------------------------------------------
// The broker: an embedded nats-server with JetStream, on a random port, storing under t.TempDir.
// ---------------------------------------------------------------------------------------------

type broker struct {
	t    testing.TB
	dir  string
	port int
	srv  *server.Server
	// maxPayload is the server's max_payload. Zero means the server's default.
	maxPayload int32
}

func startBroker(tb testing.TB) *broker {
	tb.Helper()

	return startBrokerWith(tb, 0)
}

// startBrokerWith starts a broker whose max_payload is maxPayload, or the default for zero.
func startBrokerWith(tb testing.TB, maxPayload int32) *broker {
	tb.Helper()

	b := &broker{t: tb, dir: tb.TempDir(), port: -1, maxPayload: maxPayload}
	b.run()

	addr, ok := b.srv.Addr().(*net.TCPAddr)
	require.True(tb, ok)

	b.port = addr.Port

	tb.Cleanup(func() {
		b.srv.Shutdown()
		b.srv.WaitForShutdown()
		assert.Eventually(tb, func() bool { return os.RemoveAll(b.dir) == nil }, 5*time.Second, 10*time.Millisecond)
	})

	return b
}

func (b *broker) run() {
	b.srv = natstest.RunServer(&server.Options{
		Host: "127.0.0.1", Port: b.port, NoLog: true, NoSigs: true, MaxControlLine: 4096,
		DisableShortFirstPing: true, JetStream: true, StoreDir: b.dir, MaxPayload: b.maxPayload,
	})
}

// stop shuts the server down. run starts it again on the same port and store.
func (b *broker) stop() {
	b.srv.Shutdown()
	b.srv.WaitForShutdown()
}

// restart stops the server and starts it again on the same port and store.
func (b *broker) restart() {
	b.stop()
	b.run()
}

func (b *broker) connect(tb testing.TB) *nats.Conn {
	tb.Helper()

	nc, err := nats.Connect(b.srv.ClientURL(), nats.MaxReconnects(-1), nats.ReconnectWait(20*time.Millisecond),
		nats.RetryOnFailedConnect(true))
	require.NoError(tb, err)

	return nc
}

// admin returns a JetStream handle of the test's own, to look at streams from outside a link.
func (b *broker) admin(tb testing.TB) jetstream.JetStream {
	tb.Helper()

	nc := b.connect(tb)
	tb.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	require.NoError(tb, err)

	return js
}

// The names below are the link's contract with whoever runs the broker, written out here as the
// documentation gives them: a test that finds a stream or a mark by them fails if they change.

// meterName is the instrumentation scope of the link's metrics.
const meterName = "github.com/argus-labs/world-engine/world/isc"

// inboxStream and deadStream name the two streams of the shard at addr, "<project>.<shard>".
func inboxStream(addr world.Address) string {
	return "ISC_" + strings.ReplaceAll(string(addr), ".", "_")
}

func deadStream(addr world.Address) string {
	return "ISC_DEAD_" + strings.ReplaceAll(string(addr), ".", "_")
}

// inboxSubject is where the shard at from publishes its durable messages for the shard at to.
func inboxSubject(to, from world.Address) string {
	return string(to) + ".inbox." + string(from)
}

// markKey is the key of the mark a shard keeps for one sender in one life of its storage.
func markKey(sender world.Address, history uint64) string {
	return string(sender) + "/" + strconv.FormatUint(history, 10)
}

// streamState returns the state of a stream, or false while it does not exist.
func streamState(tb testing.TB, js jetstream.JetStream, name string) (jetstream.StreamState, bool) {
	tb.Helper()

	ctx, cancel := context.WithTimeout(tb.Context(), 5*time.Second)
	defer cancel()

	stream, err := js.Stream(ctx, name)
	if err != nil {
		return jetstream.StreamState{}, false
	}

	info, err := stream.Info(ctx)
	if err != nil {
		return jetstream.StreamState{}, false
	}

	return info.State, true
}

// readVar reads the named Var[T] from sim's StateView.
func readVar[T any](tb testing.TB, sim *world.World, name string) T {
	tb.Helper()

	v, ok := sim.View().VarByName(name)
	require.True(tb, ok, "var %s not found", name)
	require.Equal(tb, reflect.TypeFor[T](), v.Entry().Type, "var %s type mismatch", name)

	return *(*T)(v.Ptr())
}

// ---------------------------------------------------------------------------------------------
// The game: a mail game. One side posts East and takes West, the other the reverse, because a
// shard cannot register one Go type as both an outbox and a command.
// ---------------------------------------------------------------------------------------------

// East and West are the messages. N numbers a sender's messages to one destination from 1, Nonce
// is the test's own mark on the message, and Live distinguishes at-most-once live sends on the
// same outbox type.
type East struct {
	N     uint64
	Nonce uint64
	Live  bool
}

type West struct {
	N     uint64
	Nonce uint64
	Live  bool
}

// Send is a player's command: post Count durable messages to the shard at To.
type Send struct {
	To    string
	Count uint32
	Nonce uint64
}

// SendLive is a player's command: send Count at-most-once live messages to the shard at To.
type SendLive struct {
	To    string
	Count uint32
	Nonce uint64
}

// Tally is one side of a correspondence: how many messages, a hash over them in order, and
// whether any came out of turn.
type Tally struct {
	Count uint64
	Hash  uint64
	// Last is the N of the last message, Bad how many messages did not have the N after the last,
	// and FirstBad the N of the first of those.
	Last     uint64
	Bad      uint64
	FirstBad uint64
}

func (t *Tally) add(n, nonce uint64) {
	if n != t.Last+1 {
		t.Bad++

		if t.FirstBad == 0 {
			t.FirstBad = n
		}
	}

	t.Last = n
	t.Count++
	t.Hash = (t.Hash*0x9E3779B97F4A7C15+n)*0xBF58476D1CE4E5B9 ^ nonce
}

// Ledger is what a shard has posted, by destination, and what it has applied, by sender. Both
// are state, so a tick lost before snapshot takes its entries back too.
type Ledger struct {
	Sent     map[string]Tally
	Got      map[string]Tally
	LiveSent map[string]Tally
	LiveGot  map[string]Tally
}

func (l *Ledger) sent(to string, nonce uint64) uint64 {
	if l.Sent == nil {
		l.Sent = make(map[string]Tally)
	}

	tally := l.Sent[to]
	tally.add(tally.Last+1, nonce)
	l.Sent[to] = tally

	return tally.Last
}

func (l *Ledger) got(sender world.Identity, n, nonce uint64) {
	if l.Got == nil {
		l.Got = make(map[string]Tally)
	}

	from, _ := sender.Address()
	tally := l.Got[string(from)]
	tally.add(n, nonce)
	l.Got[string(from)] = tally
}

func (l *Ledger) liveSent(to string, nonce uint64) uint64 {
	if l.LiveSent == nil {
		l.LiveSent = make(map[string]Tally)
	}

	tally := l.LiveSent[to]
	tally.add(tally.Last+1, nonce)
	l.LiveSent[to] = tally

	return tally.Last
}

func (l *Ledger) liveGot(sender world.Identity, n, nonce uint64) {
	if l.LiveGot == nil {
		l.LiveGot = make(map[string]Tally)
	}

	from, _ := sender.Address()
	tally := l.LiveGot[string(from)]
	tally.add(n, nonce)
	l.LiveGot[string(from)] = tally
}

// mail says how a shard's mail game is built.
type mail struct {
	// west makes the shard the one that posts West and takes East.
	west   bool
	poison uint64
	refuse uint64
	deaf   bool
	// setup, when non-nil, registers extra stores/inputs/commands/events/outboxes on reg and
	// optionally returns a per-tick update callback run after mail processing.
	setup func(reg *world.Registry) func(ctx *world.Context)
}

type mailGame struct {
	cfg mail

	isc      *intershard.State
	ledger   world.Var[Ledger]
	sends    world.Command[Send]
	liveCmds world.Command[SendLive]

	eastOut world.Outbox[East]
	westIn  world.Command[West]

	westOut world.Outbox[West]
	eastIn  world.Command[East]

	extraUpdate func(ctx *world.Context)
}

func newMailGame(m mail) world.Factory {
	return func(reg *world.Registry) world.Game {
		g := &mailGame{
			cfg:      m,
			isc:      intershard.NewState(reg),
			ledger:   world.NewVar[Ledger](reg, "mail.Ledger", world.PerWorld),
			sends:    world.NewCommand[Send](reg, "mail.Send"),
			liveCmds: world.NewCommand[SendLive](reg, "mail.SendLive"),
		}

		if m.west {
			g.westOut = world.NewOutbox[West](reg, "mail.West")
			g.eastIn = world.NewCommand[East](reg, "mail.East", world.From(world.Shards))
		} else {
			g.eastOut = world.NewOutbox[East](reg, "mail.East")
			g.westIn = world.NewCommand[West](reg, "mail.West", world.From(world.Shards))
		}

		if m.setup != nil {
			g.extraUpdate = m.setup(reg)
		}

		return g
	}
}

func (g *mailGame) Update(ctx *world.Context) {
	g.isc.Process(ctx)

	if g.cfg.west {
		g.updateWest(ctx)
	} else {
		g.updateEast(ctx)
	}

	if g.extraUpdate != nil {
		g.extraUpdate(ctx)
	}
}

func (g *mailGame) updateEast(ctx *world.Context) {
	for cmd := range g.sends.All(ctx) {
		ledger := g.ledger.Mut()

		for i := range uint64(cmd.Body.Count) {
			nonce := cmd.Body.Nonce + i
			_ = g.eastOut.PostDurable(ctx, world.Address(cmd.Body.To), East{
				N: ledger.sent(cmd.Body.To, nonce), Nonce: nonce,
			})
		}
	}

	for cmd := range g.liveCmds.All(ctx) {
		ledger := g.ledger.Mut()

		for i := range uint64(cmd.Body.Count) {
			nonce := cmd.Body.Nonce + i
			g.eastOut.SendLive(ctx, world.Address(cmd.Body.To), East{
				N: ledger.liveSent(cmd.Body.To, nonce), Nonce: nonce, Live: true,
			})
		}
	}

	if g.cfg.deaf {
		return
	}

	for cmd := range g.westIn.All(ctx) {
		if g.cfg.poison != 0 && cmd.Body.Nonce == g.cfg.poison {
			panic("mail: poison")
		}

		if g.cfg.refuse != 0 && cmd.Body.Nonce == g.cfg.refuse {
			cmd.Reject("not this one")

			continue
		}

		if cmd.Body.Live {
			g.ledger.Mut().liveGot(cmd.Sender, cmd.Body.N, cmd.Body.Nonce)
		} else {
			g.ledger.Mut().got(cmd.Sender, cmd.Body.N, cmd.Body.Nonce)
		}
	}
}

func (g *mailGame) updateWest(ctx *world.Context) {
	for cmd := range g.sends.All(ctx) {
		ledger := g.ledger.Mut()

		for i := range uint64(cmd.Body.Count) {
			nonce := cmd.Body.Nonce + i
			_ = g.westOut.PostDurable(ctx, world.Address(cmd.Body.To), West{
				N: ledger.sent(cmd.Body.To, nonce), Nonce: nonce,
			})
		}
	}

	for cmd := range g.liveCmds.All(ctx) {
		ledger := g.ledger.Mut()

		for i := range uint64(cmd.Body.Count) {
			nonce := cmd.Body.Nonce + i
			g.westOut.SendLive(ctx, world.Address(cmd.Body.To), West{
				N: ledger.liveSent(cmd.Body.To, nonce), Nonce: nonce, Live: true,
			})
		}
	}

	if g.cfg.deaf {
		return
	}

	for cmd := range g.eastIn.All(ctx) {
		if g.cfg.poison != 0 && cmd.Body.Nonce == g.cfg.poison {
			panic("mail: poison")
		}

		if g.cfg.refuse != 0 && cmd.Body.Nonce == g.cfg.refuse {
			cmd.Reject("not this one")

			continue
		}

		if cmd.Body.Live {
			g.ledger.Mut().liveGot(cmd.Sender, cmd.Body.N, cmd.Body.Nonce)
		} else {
			g.ledger.Mut().got(cmd.Sender, cmd.Body.N, cmd.Body.Nonce)
		}
	}
}

// ---------------------------------------------------------------------------------------------
// In-memory snapshot store and gated async writer mirroring world/snapshot.Writer + halt.json.
// ---------------------------------------------------------------------------------------------

type snapRecord struct {
	tick world.TickNum
	data []byte
}

// memStore holds completed snapshots and any active halt record across lives of a node.
type memStore struct {
	mu    sync.Mutex
	snaps []snapRecord
	halt  *snapshot.HaltRecord
}

func (s *memStore) put(tick world.TickNum, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Replace any snapshot of the same tick (e.g. after rollback/re-run).
	for i := range s.snaps {
		if s.snaps[i].tick == tick {
			s.snaps[i].data = data
			s.clearHaltLocked(tick)

			return
		}
	}

	s.snaps = append(s.snaps, snapRecord{tick: tick, data: data})

	const retain = 16
	if len(s.snaps) > retain {
		s.snaps = append(s.snaps[:0], s.snaps[len(s.snaps)-retain:]...)
	}

	s.clearHaltLocked(tick)
}

func (s *memStore) clearHaltLocked(tick world.TickNum) {
	if s.halt != nil && tick > s.halt.SnapshotTick {
		s.halt = nil
	}
}

func (s *memStore) latest() (snapRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.snaps) == 0 {
		return snapRecord{}, false
	}

	return s.snaps[len(s.snaps)-1], true
}

// rollbackTo drops every completed snapshot newer than tick.
func (s *memStore) rollbackTo(tick world.TickNum) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0
	for n < len(s.snaps) && s.snaps[n].tick <= tick {
		n++
	}

	if n == 0 {
		return false
	}

	s.snaps = s.snaps[:n]

	return true
}

func (s *memStore) recordHalt(rec snapshot.HaltRecord) snapshot.HaltRecord {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec.HaltCount = 1
	if s.halt != nil && s.halt.SnapshotTick == rec.SnapshotTick {
		rec.HaltCount = s.halt.HaltCount + 1
	}

	cp := rec
	s.halt = &cp

	return rec
}

func (s *memStore) checkHalt(snapTick world.TickNum) (snapshot.HaltRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.halt == nil || s.halt.SnapshotTick != snapTick {
		return snapshot.HaltRecord{}, false
	}

	return *s.halt, true
}

// snapWriter is a single-slot async snapshot writer with a hold/release gate for durability tests.
type snapWriter struct {
	store *memStore

	mu        sync.Mutex
	cond      *sync.Cond
	slot      *snapRecord
	writing   bool
	held      bool
	blocked   int
	closed    bool
	abandoned bool
	durable   world.TickNum
	submitted world.TickNum
	done      chan struct{}
}

func newSnapWriter(store *memStore, durable world.TickNum) *snapWriter {
	w := &snapWriter{
		store:     store,
		durable:   durable,
		submitted: durable,
		done:      make(chan struct{}),
	}
	w.cond = sync.NewCond(&w.mu)

	go w.run()

	return w
}

func (w *snapWriter) run() {
	defer close(w.done)

	for {
		w.mu.Lock()

		for w.slot == nil && !w.closed && !w.abandoned {
			w.cond.Wait()
		}

		if w.abandoned || w.slot == nil {
			w.mu.Unlock()

			return
		}

		job := w.slot
		w.slot = nil
		w.writing = true

		if w.held {
			w.blocked++
			w.cond.Broadcast()

			for w.held && !w.abandoned {
				w.cond.Wait()
			}

			w.blocked--
		}

		abandoned := w.abandoned
		w.mu.Unlock()

		if abandoned {
			w.mu.Lock()
			w.writing = false
			w.cond.Broadcast()
			w.mu.Unlock()

			return
		}

		w.store.put(job.tick, job.data)

		w.mu.Lock()
		if job.tick > w.durable {
			w.durable = job.tick
		}

		w.writing = false
		w.cond.Broadcast()
		w.mu.Unlock()
	}
}

func (w *snapWriter) submit(tick world.TickNum, data []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.abandoned {
		return
	}

	w.slot = &snapRecord{tick: tick, data: data}
	if tick > w.submitted {
		w.submitted = tick
	}

	w.cond.Broadcast()
}

func (w *snapWriter) hold() {
	w.mu.Lock()
	w.held = true
	w.mu.Unlock()
}

func (w *snapWriter) isHeld() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.held
}

func (w *snapWriter) release() {
	w.mu.Lock()
	w.held = false
	w.cond.Broadcast()
	w.mu.Unlock()
}

func (w *snapWriter) waitBlocked() {
	w.mu.Lock()
	defer w.mu.Unlock()

	for w.blocked == 0 {
		w.cond.Wait()
	}
}

func (w *snapWriter) durableTick() world.TickNum {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.durable
}

func (w *snapWriter) submittedTick() world.TickNum {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.submitted
}

func (w *snapWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()

	for (w.slot != nil || w.writing) && !w.abandoned {
		w.cond.Wait()
	}
}

func (w *snapWriter) close() {
	w.mu.Lock()
	w.held = false
	w.closed = true
	w.cond.Broadcast()
	w.mu.Unlock()

	<-w.done
}

func (w *snapWriter) abandon() {
	w.mu.Lock()
	w.abandoned = true
	w.held = false
	w.slot = nil
	w.cond.Broadcast()
	w.mu.Unlock()

	<-w.done
}

// ---------------------------------------------------------------------------------------------
// Contract §3.1 compile-time assertions and node host harness.
// ---------------------------------------------------------------------------------------------

// hostLink and operableLink mirror server.Link and server.OperableLink verbatim so any drift in
// signature or the unnamed ParkedDestination alias fails to compile here.
type hostLink interface {
	Recovered(sim *world.World, history uint64, durable world.TickNum, poisoned []string) error
	Admit(dst []world.InputItem) (out []world.InputItem, msgIDs []string)
	Committed(res *world.TickResult, replies []world.Reply) (acked []world.OutboxID)
	Durable(through world.TickNum)
	Flush(ctx context.Context) error
	Close(ctx context.Context) error
}

type operableLink interface {
	hostLink
	Parked() []struct {
		To       world.Address
		Refused  world.OutboxID
		Reason   string
		Since    time.Time
		Messages int
		Bytes    int
	}
	Retry(to world.Address) error
	Drop(to world.Address) error
}

var (
	_ hostLink     = (*intershard.Link)(nil)
	_ operableLink = (*intershard.Link)(nil)
)

type node struct {
	t           testing.TB
	broker      *broker
	addr        world.Address
	mail        mail
	history     uint64
	streamEpoch uint64
	// every is the periodic snapshot interval in ticks (0 disables periodic snapshots; durable
	// ticks still snapshot automatically via TickResult.SnapshotNeeded).
	every  uint64
	tune   func(*intershard.Options)
	limits world.OutboxLimits

	store *memStore

	// The fields below belong to one life of the node's process.
	nc           *nats.Conn
	shard        *world.World
	catalog      *wire.Catalog
	writer       *snapWriter
	link         *intershard.Link
	restoredTick world.TickNum
	inputs       []world.InputItem
}

// histories hands every node a history number of its own, as a host draws one for every new
// shard storage directory (host.json).
var histories atomic.Uint64

func newNode(tb testing.TB, b *broker, addr string, m mail) *node {
	tb.Helper()

	n := &node{
		t:       tb,
		broker:  b,
		addr:    world.Address(addr),
		mail:    m,
		history: 0x1000 + histories.Add(1),
		every:   64,
		store:   &memStore{},
	}

	tb.Cleanup(n.cleanup)

	return n
}

// start begins a life: a new world, restored from the latest snapshot if any, with bumped stream
// epoch and halt.json poisoned IDs handed to a fresh link.
func (n *node) start() *node {
	n.t.Helper()

	shard, err := world.New(newMailGame(n.mail), world.Options{Outbox: n.limits})
	require.NoError(n.t, err)

	catalog, err := wire.ReflectCatalog(shard.Schema())
	require.NoError(n.t, err)
	require.NoError(n.t, shard.BindCodecs(catalog.Codecs()))

	var (
		durable  world.TickNum
		poisoned []string
	)

	if snap, ok := n.store.latest(); ok {
		dec, decErr := snapshot.Decode(snap.data, catalog)
		require.NoError(n.t, decErr)
		require.NoError(n.t, shard.Load(dec))

		durable = snap.tick

		if rec, halted := n.store.checkHalt(durable); halted {
			poisoned = rec.LinkMsgIDs
		}
	}

	n.streamEpoch++
	shard.SetStreamEpoch(n.streamEpoch)

	n.restoredTick = durable
	n.writer = newSnapWriter(n.store, durable)
	n.nc = n.broker.connect(n.t)

	opts := intershard.Options{
		Address:        n.addr,
		Conn:           n.nc,
		Catalog:        catalog,
		Log:            zerolog.New(zerolog.NewTestWriter(n.t)).Level(zerolog.Disabled),
		RetryMin:       2 * time.Millisecond,
		RetryMax:       50 * time.Millisecond,
		FetchWait:      200 * time.Millisecond,
		PublishTimeout: time.Second,
	}
	if n.tune != nil {
		n.tune(&opts)
	}

	n.link, err = intershard.New(opts)
	require.NoError(n.t, err)
	require.NoError(n.t, n.link.Recovered(shard, n.history, durable, poisoned))

	n.shard, n.catalog = shard, catalog

	return n
}

// tryTick runs one tick and returns any error (including *world.PanicError, recording a halt
// record just as world/server does). It does not report durability.
func (n *node) tryTick(host ...world.InputItem) (world.TickResult, error) {
	n.t.Helper()

	var msgIDs []string

	n.inputs = append(n.inputs[:0], host...)
	n.inputs, msgIDs = n.link.Admit(n.inputs)

	res, err := n.shard.Tick(n.inputs...)
	if err != nil {
		if _, panicked := errors.AsType[*world.PanicError](err); panicked {
			n.store.recordHalt(snapshot.HaltRecord{
				SnapshotTick: n.writer.durableTick(),
				FatalTick:    n.shard.TickNum() + 1,
				LinkMsgIDs:   msgIDs,
				Panic:        err.Error(),
			})
		}

		return res, err
	}

	acked := n.link.Committed(&res, res.Replies[len(host):])
	if len(acked) > 0 {
		n.shard.AckOutbox(acked...)
	}

	periodic := n.every > 0 && uint64(res.Tick)%n.every == 0
	if res.SnapshotNeeded || periodic {
		data, encErr := snapshot.Encode(n.shard.View(), n.catalog, snapshot.Extra{})
		require.NoError(n.t, encErr)

		n.writer.submit(res.Tick, data)
	}

	return res, nil
}

// tick runs one tick and requires no error. It does not report durability.
func (n *node) tick(host ...world.InputItem) world.TickResult {
	n.t.Helper()

	res, err := n.tryTick(host...)
	require.NoError(n.t, err)

	return res
}

// durable tells the link how far snapshots are durable.
func (n *node) durable() {
	n.link.Durable(n.writer.durableTick())
}

// step is a tick followed by the durability report, which is what a host does at every tick.
func (n *node) step(host ...world.InputItem) world.TickResult {
	n.t.Helper()

	res := n.tick(host...)
	n.durable()

	return res
}

// sync ensures a snapshot of the current tick is encoded and written to the store, without
// reporting durability to the link.
func (n *node) sync() {
	n.t.Helper()

	tick := n.shard.TickNum()
	if n.writer.submittedTick() < tick {
		data, err := snapshot.Encode(n.shard.View(), n.catalog, snapshot.Extra{})
		require.NoError(n.t, err)

		n.writer.submit(tick, data)
	}

	n.writer.flush()
	require.Equal(n.t, tick, n.writer.durableTick())
}

// snapshotNow forces a fresh snapshot of the current world state (e.g. after shard.Do) and
// flushes it to the store without reporting durability to the link.
func (n *node) snapshotNow() {
	n.t.Helper()

	tick := n.shard.TickNum()

	data, err := snapshot.Encode(n.shard.View(), n.catalog, snapshot.Extra{})
	require.NoError(n.t, err)

	n.writer.submit(tick, data)
	n.writer.flush()
	require.Equal(n.t, tick, n.writer.durableTick())
}

// send returns the input of a player telling the shard to post count durable messages to another.
func (n *node) send(to *node, count uint32, nonce uint64) world.InputItem {
	return world.InputItem{
		Sender: world.PlayerIdentity("p"),
		Body:   Send{To: string(to.addr), Count: count, Nonce: nonce},
	}
}

// sendLive returns the input of a player telling the shard to send count live messages to another.
func (n *node) sendLive(to *node, count uint32, nonce uint64) world.InputItem {
	return world.InputItem{
		Sender: world.PlayerIdentity("p"),
		Body:   SendLive{To: string(to.addr), Count: count, Nonce: nonce},
	}
}

// crash ends the life abruptly: the link stops where it is without flushing or acking, any
// uncompleted snapshot is abandoned, and only already-completed snapshots in store survive.
func (n *node) crash() {
	n.t.Helper()

	n.kill()
	n.writer.abandon()
	_ = n.shard.Close()
	n.shard, n.writer, n.link = nil, nil, nil
}

func (n *node) kill() {
	n.t.Helper()

	ctx, cancel := context.WithTimeout(n.t.Context(), waitLimit)
	defer cancel()

	require.NoError(n.t, n.link.Kill(ctx))

	n.nc.Close()
}

// stop ends the life cleanly: snapshots final state, reports Durable, calls Flush then Close.
func (n *node) stop() {
	n.t.Helper()

	ctx, cancel := context.WithTimeout(n.t.Context(), waitLimit)
	defer cancel()

	n.writer.release()
	n.sync()
	n.durable()

	require.NoError(n.t, n.link.Flush(ctx))
	require.NoError(n.t, n.link.Close(ctx))
	n.writer.close()
	require.NoError(n.t, n.shard.Close())
	n.nc.Close()

	n.shard, n.writer, n.link = nil, nil, nil
}

func (n *node) cleanup() {
	if n.link == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	if n.writer != nil {
		n.writer.abandon()
	}

	_ = n.link.Close(ctx)

	if n.shard != nil {
		_ = n.shard.Close()
	}

	if n.nc != nil {
		n.nc.Close()
	}
}

// ledger returns the shard's ledger.
func (n *node) ledger() Ledger {
	n.t.Helper()

	return readVar[Ledger](n.t, n.shard, "mail.Ledger")
}

// sentTo and gotFrom return one side of the durable correspondence with another node.
func (n *node) sentTo(other *node) Tally {
	return n.ledger().Sent[string(other.addr)]
}

func (n *node) gotFrom(other *node) Tally {
	return n.ledger().Got[string(other.addr)]
}

// liveSentTo and liveGotFrom return one side of the live correspondence with another node.
func (n *node) liveSentTo(other *node) Tally {
	return n.ledger().LiveSent[string(other.addr)]
}

func (n *node) liveGotFrom(other *node) Tally {
	return n.ledger().LiveGot[string(other.addr)]
}

// outbox returns how many durable messages the shard's outboxes hold.
func (n *node) outbox() int {
	total := 0

	view := n.shard.View()
	for i := range view.Outboxes() {
		total += view.Outbox(i).Len()
	}

	return total
}

// pump ticks the nodes, with their durability reports, until cond holds. It fails the test when
// that takes longer than waitLimit.
func pump(tb testing.TB, cond func() bool, what string, nodes ...*node) {
	tb.Helper()

	deadline := time.Now().Add(waitLimit)

	for !cond() {
		if time.Now().After(deadline) {
			for _, n := range nodes {
				tb.Logf("%s: tick %d durable %d outbox %d stats %+v", n.addr, n.shard.TickNum(),
					n.writer.durableTick(), n.outbox(), n.link.Stats())
			}

			require.FailNow(tb, "timed out", "waiting for: %s", what)
		}

		for _, n := range nodes {
			n.step()
		}

		// Polling: the link's goroutines and the broker do the work this loop waits for.
		time.Sleep(200 * time.Microsecond)
	}
}

// await polls cond without ticking anything.
func await(tb testing.TB, cond func() bool, what string) {
	tb.Helper()

	deadline := time.Now().Add(waitLimit)

	for !cond() {
		if time.Now().After(deadline) {
			require.FailNow(tb, "timed out", "waiting for: %s", what)
		}

		time.Sleep(200 * time.Microsecond)
	}
}

// settled reports whether everything a posted durably to b has arrived, exactly as posted, and
// nothing is left on the way: a's outbox is empty and b's stream holds nothing unacknowledged.
func settled(tb testing.TB, js jetstream.JetStream, a, b *node) bool {
	tb.Helper()

	sent, got := a.sentTo(b), b.gotFrom(a)
	if sent.Count != got.Count || a.outbox() != 0 {
		return false
	}

	state, ok := streamState(tb, js, inboxStream(b.addr))

	return ok && state.Msgs == 0
}

// requireCorrespondence asserts that b applied exactly what a posted durably to it, in order.
func requireCorrespondence(tb testing.TB, a, b *node) {
	tb.Helper()

	sent, got := a.sentTo(b), b.gotFrom(a)
	require.Equal(tb, sent.Count, got.Count, "%s -> %s: count mismatch", a.addr, b.addr)
	require.Equal(tb, sent.Hash, got.Hash, "%s -> %s: hash mismatch (sent %+v, got %+v)", a.addr, b.addr, sent, got)
	require.Zero(tb, got.Bad, "%s -> %s: %d out-of-order messages (first bad N=%d)",
		a.addr, b.addr, got.Bad, got.FirstBad)
}
