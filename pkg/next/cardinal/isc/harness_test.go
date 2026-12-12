package isc_test

import (
	"context"
	"net"
	"os"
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

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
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

func startBroker(t testing.TB) *broker {
	t.Helper()

	return startBrokerWith(t, 0)
}

// startBrokerWith starts a broker whose max_payload is maxPayload, or the default for zero.
func startBrokerWith(t testing.TB, maxPayload int32) *broker {
	t.Helper()

	b := &broker{t: t, dir: t.TempDir(), port: -1, maxPayload: maxPayload}
	b.run()

	addr, ok := b.srv.Addr().(*net.TCPAddr)
	require.True(t, ok)

	b.port = addr.Port

	// Shutdown does not wait for a consumer's state flusher that is mid-write, so the store can
	// gain a file after it returns. Remove the store once that write lands, before t.TempDir's
	// cleanup, which fails on a directory that is not empty.
	t.Cleanup(func() {
		b.srv.Shutdown()
		assert.Eventually(t, func() bool { return os.RemoveAll(b.dir) == nil }, 5*time.Second, 10*time.Millisecond)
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

func (b *broker) connect(t testing.TB) *nats.Conn {
	t.Helper()

	nc, err := nats.Connect(b.srv.ClientURL(), nats.MaxReconnects(-1), nats.ReconnectWait(20*time.Millisecond),
		nats.RetryOnFailedConnect(true))
	require.NoError(t, err)

	return nc
}

// admin returns a JetStream handle of the test's own, to look at streams from outside a link.
func (b *broker) admin(t testing.TB) jetstream.JetStream {
	t.Helper()

	nc := b.connect(t)
	t.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	require.NoError(t, err)

	return js
}

// The names below are the link's contract with whoever runs the broker, written out here as the
// documentation gives them: a test that finds a stream or a mark by them fails if they change.

// meterName is the instrumentation scope of the link's metrics.
const meterName = "github.com/argus-labs/world-engine/pkg/next/cardinal/isc"

// inboxStream and deadStream name the two streams of the shard at addr, "<project>.<shard>".
func inboxStream(addr cardinal.Address) string {
	return "ISC_" + strings.ReplaceAll(string(addr), ".", "_")
}

func deadStream(addr cardinal.Address) string {
	return "ISC_DEAD_" + strings.ReplaceAll(string(addr), ".", "_")
}

// inboxSubject is where the shard at from publishes its messages for the shard at to.
func inboxSubject(to, from cardinal.Address) string {
	return string(to) + ".inbox." + string(from)
}

// markKey is the key of the mark a shard keeps for one sender in one life of its journal.
func markKey(sender cardinal.Address, history uint64) string {
	return string(sender) + "/" + strconv.FormatUint(history, 10)
}

// streamState returns the state of a stream, or false while it does not exist.
func streamState(t testing.TB, js jetstream.JetStream, name string) (jetstream.StreamState, bool) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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

// ---------------------------------------------------------------------------------------------
// The game: a mail module. One side posts East and takes West, the other the reverse, because a
// shard cannot declare one type as both an outbox and a command.
// ---------------------------------------------------------------------------------------------

// East and West are the messages. N numbers a sender's messages to one destination from 1, and
// Nonce is the test's own mark on the message.
type East struct {
	N     uint64
	Nonce uint64
}

type West struct {
	N     uint64
	Nonce uint64
}

// Send is a player's command: post Count messages to the shard at To.
type Send struct {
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
// are state, so a tick a crash takes back takes its entries back too.
type Ledger struct {
	Sent cardinal.Map[string, Tally]
	Got  cardinal.Map[string, Tally]
}

func (l *Ledger) sent(to string, nonce uint64) uint64 {
	tally, _ := l.Sent.Get(to)
	tally.add(tally.Last+1, nonce)
	l.Sent.Set(to, tally)

	return tally.Last
}

func (l *Ledger) got(sender cardinal.Identity, n, nonce uint64) {
	from, _ := sender.Shard()
	tally, _ := l.Got.Get(from)
	tally.add(n, nonce)
	l.Got.Set(from, tally)
}

// eastSide is the mail system of the shard that posts East and takes West.
type eastSide struct {
	Sends  cardinal.Cmds[Send]
	In     cardinal.Cmds[West]
	Out    cardinal.Post[East]
	Ledger cardinal.WriteSingleton[Ledger]

	// Poison is the nonce of a message that makes the system panic, and Refuse the nonce of one
	// the system rejects. Zero means none.
	Poison uint64
	Refuse uint64
	// Deaf makes the system leave its inbound commands alone.
	Deaf bool
}

func (s eastSide) Run(cardinal.Tick) {
	s.Sends.Each(func(cmd cardinal.Cmd[Send]) error {
		ledger := s.Ledger.Mut()

		for i := range uint64(cmd.Body.Count) {
			nonce := cmd.Body.Nonce + i
			s.Out.To(cardinal.Address(cmd.Body.To), East{N: ledger.sent(cmd.Body.To, nonce), Nonce: nonce})
		}

		return nil
	})

	if s.Deaf {
		return
	}

	s.In.Each(func(cmd cardinal.Cmd[West]) error {
		if s.Poison != 0 && cmd.Body.Nonce == s.Poison {
			panic("mail: poison")
		}

		if s.Refuse != 0 && cmd.Body.Nonce == s.Refuse {
			return cardinal.Reject("not this one")
		}

		s.Ledger.Mut().got(cmd.Sender, cmd.Body.N, cmd.Body.Nonce)

		return nil
	})
}

// westSide is the mail system of the shard that posts West and takes East.
type westSide struct {
	Sends  cardinal.Cmds[Send]
	In     cardinal.Cmds[East]
	Out    cardinal.Post[West]
	Ledger cardinal.WriteSingleton[Ledger]

	Poison uint64
	Refuse uint64
	Deaf   bool
}

func (s westSide) Run(cardinal.Tick) {
	s.Sends.Each(func(cmd cardinal.Cmd[Send]) error {
		ledger := s.Ledger.Mut()

		for i := range uint64(cmd.Body.Count) {
			nonce := cmd.Body.Nonce + i
			s.Out.To(cardinal.Address(cmd.Body.To), West{N: ledger.sent(cmd.Body.To, nonce), Nonce: nonce})
		}

		return nil
	})

	if s.Deaf {
		return
	}

	s.In.Each(func(cmd cardinal.Cmd[East]) error {
		if s.Poison != 0 && cmd.Body.Nonce == s.Poison {
			panic("mail: poison")
		}

		if s.Refuse != 0 && cmd.Body.Nonce == s.Refuse {
			return cardinal.Reject("not this one")
		}

		s.Ledger.Mut().got(cmd.Sender, cmd.Body.N, cmd.Body.Nonce)

		return nil
	})
}

// mail says how a shard's mail module is built.
type mail struct {
	// west makes the shard the one that posts West and takes East.
	west   bool
	poison uint64
	refuse uint64
	deaf   bool
	// extra are more parts for the mail module, and stage the stage its systems go in.
	extra []cardinal.Part
	stage cardinal.StageName
}

const mailModule = "mail"

func (m mail) modules() []cardinal.ModuleDef {
	parts := []cardinal.Part{
		cardinal.Singleton[Ledger](cardinal.PerShard),
		cardinal.Command[Send](),
	}

	var system cardinal.Part

	if m.west {
		parts = append(parts, cardinal.Outbox[West](), cardinal.Command[East](cardinal.From(cardinal.Shards)))
		system = cardinal.System(westSide{Poison: m.poison, Refuse: m.refuse, Deaf: m.deaf})
	} else {
		parts = append(parts, cardinal.Outbox[East](), cardinal.Command[West](cardinal.From(cardinal.Shards)))
		system = cardinal.System(eastSide{Poison: m.poison, Refuse: m.refuse, Deaf: m.deaf})
	}

	var opts []isc.ModuleOption

	if m.stage != "" {
		system = cardinal.Stage(m.stage, system)
		opts = append(opts, isc.InStage(m.stage))
	}

	parts = append(append(parts, system), m.extra...)

	return []cardinal.ModuleDef{cardinal.Module(mailModule, parts...), isc.Module(opts...)}
}

func (m mail) shardOptions() cardinal.ShardOptions {
	if m.stage == "" {
		return cardinal.ShardOptions{}
	}

	return cardinal.ShardOptions{Stages: []cardinal.StageName{m.stage}}
}

// ---------------------------------------------------------------------------------------------
// Storage that can withhold sync, and so hold the journal's durable watermark back.
// ---------------------------------------------------------------------------------------------

type gate struct {
	*journal.MemStorage

	mu      sync.Mutex
	cond    *sync.Cond
	held    bool
	blocked int
}

func newGate(mem *journal.MemStorage) *gate {
	g := &gate{MemStorage: mem}
	g.cond = sync.NewCond(&g.mu)

	return g
}

// SyncSegment waits while the gate is held. What the journal's writer appended before the call
// is written, as the bytes a process has handed to the operating system are, and is not synced.
func (g *gate) SyncSegment(ctx context.Context, id uint64) error {
	g.mu.Lock()
	g.blocked++
	g.cond.Broadcast()

	for g.held {
		g.cond.Wait()
	}

	g.blocked--
	g.mu.Unlock()

	return g.MemStorage.SyncSegment(ctx, id)
}

func (g *gate) hold() {
	g.mu.Lock()
	g.held = true
	g.mu.Unlock()
}

func (g *gate) isHeld() bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.held
}

func (g *gate) release() {
	g.mu.Lock()
	g.held = false
	g.cond.Broadcast()
	g.mu.Unlock()
}

// waitBlocked returns when a sync is waiting at the gate. The journal's writer appends a batch
// of records and then syncs it, so the records of the ticks run since the gate was held are
// written, provided the tick before them was in the same segment: the first record after a
// snapshot starts a segment, and starting one syncs before it appends. Tests that need "written
// and not synced" therefore run a tick, and sync, before they hold the gate.
func (g *gate) waitBlocked() {
	g.mu.Lock()
	defer g.mu.Unlock()

	for g.blocked == 0 {
		g.cond.Wait()
	}
}

// ---------------------------------------------------------------------------------------------
// A node plays the host for one shard: journal driver, shard, link, in that order.
// ---------------------------------------------------------------------------------------------

// hostLink is the interface a host calls a link through, as the host declares it. The link does
// not import the host, so this is what keeps the two from drifting apart unnoticed.
type hostLink interface {
	Recovered(shard *cardinal.Shard, history uint64, durable cardinal.TickNum) error
	Admit(dst []cardinal.Input) []cardinal.Input
	Committed(res *cardinal.TickResult, replies []cardinal.Reply)
	Durable(through cardinal.TickNum)
	Close(ctx context.Context) error
}

var _ hostLink = (*isc.Link)(nil)

type crashKind bool

const (
	// machineCrash keeps what was synced: ticks the journal had not made durable are gone.
	machineCrash crashKind = false
	// processCrash keeps what was written: every tick whose record reached the storage survives.
	processCrash crashKind = true
)

func (k crashKind) String() string {
	if k == processCrash {
		return "process crash"
	}

	return "machine crash"
}

type node struct {
	t       testing.TB
	broker  *broker
	addr    cardinal.Address
	mail    mail
	history uint64
	// every is the journal's snapshot interval, and tune adjusts the link's options.
	every uint64
	tune  func(*isc.Options)
	// limits are the shard's outbox limits. With sized set, their Size is isc.Sizer's.
	limits cardinal.OutboxLimits
	sized  bool

	storage *gate

	// The fields below belong to one life of the node's process.
	nc       *nats.Conn
	shard    *cardinal.Shard
	catalog  *wire.Catalog
	journal  *journal.Journal
	driver   *journal.Driver
	link     *isc.Link
	recovery journal.Recovery
	inputs   []cardinal.Input
}

// histories hands every node a history number of its own, as a host draws one for every journal
// it starts from nothing.
var histories atomic.Uint64

func newNode(t testing.TB, b *broker, addr string, m mail) *node {
	t.Helper()

	n := &node{
		t: t, broker: b, addr: cardinal.Address(addr), mail: m, history: 0x1000 + histories.Add(1),
		every: 64, storage: newGate(journal.NewMemStorage()),
	}

	t.Cleanup(n.cleanup)

	return n
}

// start begins a life: a new shard, recovered from the node's storage, and a new link.
func (n *node) start() *node {
	n.t.Helper()

	shardOpts := n.mail.shardOptions()
	shardOpts.Outbox = n.limits

	if n.sized {
		// The sizer is built from the lock, which a host reads from its file before it builds the
		// shard; here a first shard of the same modules gives it.
		probe, err := cardinal.NewShard(n.mail.shardOptions(), n.mail.modules()...)
		require.NoError(n.t, err)

		schema, err := wire.Reflect(probe.Schema())
		require.NoError(n.t, err)

		shardOpts.Outbox.Size = isc.Sizer(n.addr, string(wire.NewLock(schema).Format()))
	}

	shard, err := cardinal.NewShard(shardOpts, n.mail.modules()...)
	require.NoError(n.t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(n.t, err)

	lock := wire.NewLock(schema)

	catalog, err := wire.Bind(shard.Schema(), lock)
	require.NoError(n.t, err)

	n.journal, err = journal.Open(n.storage, journal.Options{
		Catalog: catalog, Lock: string(lock.Format()), SnapshotEvery: n.every, Shard: n.mail.shardOptions(),
	})
	require.NoError(n.t, err)

	n.recovery, err = n.journal.Recover(shard)
	require.NoError(n.t, err)

	n.driver, err = journal.NewDriver(n.journal, shard)
	require.NoError(n.t, err)

	n.nc = n.broker.connect(n.t)

	opts := isc.Options{
		Address: n.addr, Conn: n.nc, Catalog: catalog,
		Log:      zerolog.New(zerolog.NewTestWriter(n.t)).Level(zerolog.Disabled),
		RetryMin: 2 * time.Millisecond, RetryMax: 50 * time.Millisecond, FetchWait: 200 * time.Millisecond,
		PublishTimeout: time.Second,
	}
	if n.tune != nil {
		n.tune(&opts)
	}

	n.link, err = isc.New(opts)
	require.NoError(n.t, err)
	require.NoError(n.t, n.link.Recovered(shard, n.history, n.driver.Durable()))

	n.shard, n.catalog = shard, catalog

	return n
}

// tick runs one tick: the host's inputs, then the link's. It does not report durability.
func (n *node) tick(host ...cardinal.Input) cardinal.TickResult {
	n.t.Helper()

	n.inputs = append(n.inputs[:0], host...)
	n.inputs = n.link.Admit(n.inputs)

	res, err := n.driver.Tick(cardinal.TickInput{Inputs: n.inputs})
	require.NoError(n.t, err)

	n.link.Committed(&res, res.Replies[len(host):])

	return res
}

// durable tells the link how far the journal is synced.
func (n *node) durable() {
	n.link.Durable(n.driver.Durable())
}

// step is a tick followed by the durability report, which is what a host does at every tick.
func (n *node) step(host ...cardinal.Input) cardinal.TickResult {
	n.t.Helper()

	res := n.tick(host...)
	n.durable()

	return res
}

// sync waits until the journal has synced everything, without telling the link.
func (n *node) sync() {
	n.t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	require.NoError(n.t, n.journal.Sync(ctx))
	require.Equal(n.t, n.shard.TickNum(), n.driver.Durable())
}

// send returns the input of a player telling the shard to post count messages to another.
func (n *node) send(to *node, count uint32, nonce uint64) cardinal.Input {
	return cardinal.Input{
		Sender: cardinal.PlayerIdentity("p"),
		Body:   Send{To: string(to.addr), Count: count, Nonce: nonce},
	}
}

// crash ends the life the way a crash does: the link stops where it is, with no last
// acknowledgements, the connection goes, and the storage keeps what a crash of that kind keeps.
func (n *node) crash(kind crashKind) {
	n.t.Helper()

	n.kill()

	old := n.storage

	if kind == processCrash {
		n.storage = newGate(old.Clone())
	} else {
		n.storage = newGate(old.Crash())
	}

	// The dead process's journal still has a writer. Let it finish into the storage nobody will
	// read again.
	n.abandon(old)
}

func (n *node) kill() {
	n.t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	require.NoError(n.t, n.link.Kill(ctx))

	n.nc.Close()
}

func (n *node) abandon(old *gate) {
	old.release()

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	_ = n.journal.Close(ctx)
	n.shard, n.journal, n.driver, n.link = nil, nil, nil, nil
}

// stop ends the life cleanly.
func (n *node) stop() {
	n.t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	n.storage.release()
	n.durable()
	require.NoError(n.t, n.link.Close(ctx))
	require.NoError(n.t, n.driver.Close(ctx))
	n.nc.Close()

	// A closed MemStorage keeps its bytes: the next life recovers from it.
	n.storage = newGate(n.storage.Clone())
	n.shard, n.journal, n.driver, n.link = nil, nil, nil, nil
}

func (n *node) cleanup() {
	if n.link == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	n.storage.release()

	_ = n.link.Close(ctx)
	_ = n.journal.Close(ctx)

	n.nc.Close()
}

// ledger returns the shard's ledger.
func (n *node) ledger() Ledger {
	ledger, ok := cardinal.GetSingleton[Ledger](n.shard)
	require.True(n.t, ok)

	return ledger
}

// sentTo and gotFrom return one side of the correspondence with another node.
func (n *node) sentTo(other *node) Tally {
	tally, _ := n.ledger().Sent.Get(string(other.addr))

	return tally
}

func (n *node) gotFrom(other *node) Tally {
	tally, _ := n.ledger().Got.Get(string(other.addr))

	return tally
}

// outbox returns how many messages the shard's outbox holds.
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
func pump(t testing.TB, cond func() bool, what string, nodes ...*node) {
	t.Helper()

	deadline := time.Now().Add(waitLimit)

	for !cond() {
		if time.Now().After(deadline) {
			for _, n := range nodes {
				t.Logf("%s: tick %d durable %d outbox %d stats %+v", n.addr, n.shard.TickNum(), n.driver.Durable(),
					n.outbox(), n.link.Stats())
			}

			require.FailNow(t, "timed out", "waiting for: %s", what)
		}

		for _, n := range nodes {
			n.step()
		}

		// Polling: the link's goroutines and the broker do the work this loop waits for.
		time.Sleep(200 * time.Microsecond)
	}
}

// await polls cond without ticking anything.
func await(t testing.TB, cond func() bool, what string) {
	t.Helper()

	deadline := time.Now().Add(waitLimit)

	for !cond() {
		if time.Now().After(deadline) {
			require.FailNow(t, "timed out", "waiting for: %s", what)
		}

		time.Sleep(200 * time.Microsecond)
	}
}

// settled reports whether everything a posted to b has arrived, exactly as posted, and nothing
// is left on the way: a's outbox is empty and b's stream holds nothing unacknowledged.
func settled(t testing.TB, js jetstream.JetStream, a, b *node) bool {
	t.Helper()

	sent, got := a.sentTo(b), b.gotFrom(a)
	if sent.Count != got.Count || a.outbox() != 0 {
		return false
	}

	state, ok := streamState(t, js, inboxStream(b.addr))

	return ok && state.Msgs == 0
}

// requireCorrespondence asserts that b applied exactly what a posted to it, in order.
func requireCorrespondence(t testing.TB, a, b *node) {
	t.Helper()

	sent, got := a.sentTo(b), b.gotFrom(a)

	require.Zerof(t, got.Bad, "%s applied %d messages from %s out of turn, first at N=%d (got %+v)",
		b.addr, got.Bad, a.addr, got.FirstBad, got)
	require.Equalf(t, sent.Count, got.Count, "%s posted %d and %s applied %d", a.addr, sent.Count, b.addr, got.Count)
	require.Equal(t, sent.Hash, got.Hash, "the messages applied are not the messages posted")
}
