package session_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// -------------------------------------------------------------------------------------------------
// The game the transport's tests serve
// -------------------------------------------------------------------------------------------------

// Clock is a public var that changes every tick, so every frame carries something.
type Clock struct {
	Ticks uint64
}

// Note is an owner-visible row: the last value its owner put.
type Note struct {
	Value int64
}

// Put is the command the tests send. A negative value is rejected.
type Put struct {
	Value int64
	Pad   string
}

// Applied counts the Put commands that ran, by value: a command that ran twice shows here.
type Applied struct {
	Runs map[int64]uint32
}

// Blast is a host input that makes the shard emit Bytes of event payload to everyone.
type Blast struct {
	Bytes  uint32
	Number uint64
}

// Blob is the event a Blast emits.
type Blob struct {
	Number uint64
	Data   string
}

// Seen records the session signals the shard received, in order.
type Seen struct {
	Log []string
}

type probeGame struct {
	Clock   world.Var[Clock]
	Applied world.Var[Applied]
	Seen    world.Var[Seen]
	Notes   world.Table[Note]
	Puts    world.Command[Put]
	Blasts  world.Input[Blast]
	Blobs   world.Event[Blob]
	Signals session.Signals

	// panicOnValue, when non-zero, causes Put with that value to panic inside Update.
	panicOnValue int64
	ownerNote    map[world.Identity]world.Entity
}

func newProbeFactory(extra func(*world.Registry), panicOn int64) (world.Factory, **probeGame) {
	var out *probeGame

	factory := func(reg *world.Registry) world.Game {
		g := &probeGame{
			Clock:        world.NewVar[Clock](reg, "probe.Clock", world.Public),
			Applied:      world.NewVar[Applied](reg, "probe.Applied", world.Public),
			Seen:         world.NewVar[Seen](reg, "probe.Seen", world.Public),
			Notes:        world.NewTable[Note](reg, "probe.Note", world.Owner),
			Puts:         world.NewCommand[Put](reg, "probe.Put"),
			Blasts:       world.NewInput[Blast](reg, "probe.Blast"),
			Blobs:        world.NewEvent[Blob](reg, "probe.Blob"),
			Signals:      session.NewSignals(reg),
			panicOnValue: panicOn,
			ownerNote:    make(map[world.Identity]world.Entity),
		}

		if extra != nil {
			extra(reg)
		}

		out = g

		return g
	}

	return factory, &out
}

func (g *probeGame) Update(ctx *world.Context) {
	g.Clock.Mut().Ticks++

	for cmd := range g.Puts.All(ctx) {
		val := cmd.Body.Value
		if g.panicOnValue != 0 && val == g.panicOnValue {
			panic("probe panic on poison value")
		}

		if val < 0 {
			cmd.Reject("negative")

			continue
		}

		applied := g.Applied.Mut()
		if applied.Runs == nil {
			applied.Runs = make(map[int64]uint32)
		}

		applied.Runs[val]++

		e, ok := g.ownerNote[cmd.Sender]
		if !ok || !ctx.Entities.Alive(e) {
			e = ctx.Entities.Spawn(cmd.Sender)
			g.ownerNote[cmd.Sender] = e
		}

		g.Notes.Set(e, Note{Value: val})
	}

	for in := range g.Blasts.All(ctx) {
		g.Blobs.Broadcast(ctx, Blob{Number: in.Body.Number, Data: incompressible(int(in.Body.Bytes))})
	}

	seen := g.Seen.Mut()

	for c := range g.Signals.Connected.All(ctx) {
		seen.Log = append(seen.Log, "+"+string(c.Body.Identity))
	}

	for d := range g.Signals.Disconnected.All(ctx) {
		seen.Log = append(seen.Log, "-"+string(d.Body.Identity))
	}
}

// incompressible returns n bytes that a compressor cannot shrink, so that a test that fills a
// stream's buffers fills them with what it sent.
func incompressible(n int) string {
	var b strings.Builder

	b.Grow(n)

	state := uint64(0x9e3779b97f4a7c15)
	for b.Len() < n {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		b.WriteByte(byte('!' + state%90))
	}

	return b.String()
}

// -------------------------------------------------------------------------------------------------
// Harness
// -------------------------------------------------------------------------------------------------

const testTickRate = 50

// harness is a shard, its builder and a transport server behind a real HTTP/2 listener. The test
// plays the tick loop: it calls tick, on its own goroutine, whenever it wants a tick to run.
type harness struct {
	t       *testing.T
	shard   *world.World
	game    *probeGame
	catalog *wire.Catalog
	builder *worldsync.Builder
	srv     *session.Server
	http    *httptest.Server
	putID   uint32
	blobID  uint32

	// taken is the durable store's record of the sequence space numbers its hosts have reserved,
	// for a harness that plays a shard with persistent snapshots.
	taken *numbers
	// mu serializes the ticks of tests that tick from more than one goroutine.
	mu     sync.Mutex
	blasts []world.InputItem
	inputs []world.InputItem
	// exits records when each stream's handler returned, by the test stream ID header.
	exitsMu sync.Mutex
	exits   map[string]time.Time
	streams atomic.Int64
	// transports are the HTTP transports of the test's clients, to be closed at the end.
	transports []*http.Transport
}

const testStreamIDHeader = "X-Test-Stream-Id"

func newHarness(t *testing.T, tune func(*session.Options)) *harness {
	t.Helper()

	return newHarnessOf(t, harnessGame{}, tune)
}

// harnessGame changes the game a harness serves.
type harnessGame struct {
	// extra registers additional types on the shard's registry.
	extra func(*world.Registry)
	// lock returns the lock the shard is bound to, given its schema. Nil means a new lock.
	lock func(wire.Schema) *wire.Lock
	// panicOnValue, when non-zero, causes Put with that value to panic inside Update.
	panicOnValue int64
}

func newHarnessOf(t *testing.T, game harnessGame, tune func(*session.Options)) *harness {
	t.Helper()

	factory, gamePtr := newProbeFactory(game.extra, game.panicOnValue)

	shard, err := world.New(factory, world.Options{TickRate: testTickRate})
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	lock := wire.NewLock(schema)
	if game.lock != nil {
		lock = game.lock(schema)
	}

	catalog, err := wire.Bind(shard.Schema(), lock, wire.WithReflection())
	require.NoError(t, err)
	require.NoError(t, shard.BindCodecs(catalog.Codecs()))

	builder, err := worldsync.NewBuilder(shard, catalog)
	require.NoError(t, err)

	// The interceptor a host puts in front of the handlers, so that the tests run them as a host
	// does: it keeps state per stream that the handlers must not use from two goroutines.
	telemetry, err := otelconnect.NewInterceptor()
	require.NoError(t, err)

	opts := session.Options{
		Catalog:       catalog,
		Builder:       builder,
		Authenticator: session.DevAuthenticator{},
		StreamEpoch:   77,
		TickRate:      testTickRate,
		Notices:       session.HasSignals(shard.Schema()),
		Interceptors:  []connect.Interceptor{telemetry},
	}
	if tune != nil {
		tune(&opts)
	}

	srv, err := session.New(opts)
	require.NoError(t, err)

	h := &harness{
		t: t, shard: shard, game: *gamePtr, catalog: catalog, builder: builder, srv: srv,
		exits: make(map[string]time.Time),
	}

	put, ok := catalog.ByName("probe.Put")
	require.True(t, ok)

	blob, ok := catalog.ByName("probe.Blob")
	require.True(t, ok)

	h.putID, h.blobID = put.ID, blob.ID

	path, handler := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)

	h.http = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r)

		if id := r.Header.Get(testStreamIDHeader); id != "" {
			h.exitsMu.Lock()
			h.exits[id] = time.Now()
			h.exitsMu.Unlock()
		}
	}))
	h.http.Config = session.NewHTTPServer(h.http.Config.Handler)
	h.http.Start()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_ = srv.Shutdown(ctx)

		h.http.CloseClientConnections()
		h.http.Close()
	})

	return h
}

// blast makes the next tick emit an event of n bytes to every session.
func (h *harness) blast(number uint64, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.blasts = append(h.blasts, world.InputItem{
		Sender: world.HostIdentity, Body: Blast{Bytes: uint32(n), Number: number},
	})
}

// tick runs one tick as a host's loop does and returns its number.
func (h *harness) tick() world.TickNum {
	h.t.Helper()

	tick, err := h.tickErr()
	require.NoError(h.t, err)

	return tick
}

// tickErr runs one tick without calling [testing.TB] fail helpers so background goroutines can
// return errors to the test goroutine cleanly.
func (h *harness) tickErr() (world.TickNum, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.srv.Poll()

	h.inputs = h.srv.Inputs(h.inputs[:0])
	fromSessions := len(h.inputs)
	h.inputs = append(h.inputs, h.blasts...)
	h.blasts = h.blasts[:0]

	res, err := h.shard.Tick(h.inputs...)
	if err != nil {
		return 0, err
	}

	framed := res
	framed.Replies = h.srv.Committed(res.Tick, res.Replies[:fromSessions])

	frames, err := h.builder.Build(framed)
	if err != nil {
		return 0, err
	}

	h.srv.Publish(res.Tick, frames)

	return res.Tick, nil
}

// poll lets the server see what arrived without running a tick, as a paused host does.
func (h *harness) poll() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.srv.Poll()
}

// ticks runs ticks in the background, one every interval, until the returned stop is called. It
// records how long each took.
func (h *harness) ticks(interval time.Duration) func() []time.Duration {
	type result struct {
		took []time.Duration
		err  error
	}

	done := make(chan struct{})
	finished := make(chan result, 1)

	go func() {
		var res result

		defer func() { finished <- res }()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				start := time.Now()

				if _, err := h.tickErr(); err != nil {
					res.err = err

					return
				}

				res.took = append(res.took, time.Since(start))
			}
		}
	}()

	return func() []time.Duration {
		h.t.Helper()
		close(done)

		res := <-finished
		require.NoError(h.t, res.err)

		return res.took
	}
}

func (h *harness) exitedAt(id string) (time.Time, bool) {
	h.exitsMu.Lock()
	defer h.exitsMu.Unlock()

	at, ok := h.exits[id]

	return at, ok
}

// -------------------------------------------------------------------------------------------------
// Test client
// -------------------------------------------------------------------------------------------------

// client is one session of the test: the stream, the mirror its messages are applied to, and what
// they said.
type client struct {
	t      *testing.T
	h      *harness
	id     string
	sess   *session.ClientSession
	mirror *worldsync.Mirror
	hello  *worldv3.ClientHello
	cancel context.CancelFunc

	mu      sync.Mutex
	replies map[uint64][]worldsync.Reply
	blobs   []uint64
	applied int
	err     error
	// done closes when the stream has ended and err is set.
	done chan struct{}
	// hold stops the reader between two messages while it is held.
	hold sync.Mutex
}

type clientOptions struct {
	// window, when above zero, is the HTTP/2 flow-control window of the session's stream. A
	// small one lets a test stall one stream without megabytes of traffic.
	window int
	// epoch overrides the protocol epoch of the hello.
	epoch *uint32
	// hash overrides the schema hash of the hello.
	hash *[]byte
	// lastStream is the stream epoch the client says it held.
	lastStream uint64
	// hello, when set, is the hello the client sends: the one a mirror gives, which carries the
	// reconnect token. Without it the client sends a hello with no token field, which is that of a
	// client that has just started.
	hello *worldv3.ClientHello
	// via, when set, is the HTTP client the session is opened with: sessions opened with one
	// client share its HTTP/2 connection. Without it the session gets a connection of its own.
	via *http.Client
	// protocol, when set, is the RPC protocol the session speaks instead of Connect's own:
	// connect.WithGRPC or connect.WithGRPCWeb.
	protocol connect.ClientOption
}

// fresh is the options of a client instance that has just started: its hello asks for a sequence
// space of its own.
func (h *harness) fresh() clientOptions {
	return clientOptions{hello: worldsync.NewMirror(h.catalog).Hello()}
}

// again is the options of the same client instance opening another session: its hello carries the
// stream epoch and the reconnect token of the hello it was sent.
func (c *client) again() clientOptions {
	c.mu.Lock()
	defer c.mu.Unlock()

	hello := c.mirror.Hello()
	// This harness keeps a separate reader and mirror per stream so it
	// can observe both sides of a replacement. Carry the instance's count
	// forward when the server kept its token.
	if slices.Equal(hello.GetReconnectToken(), c.hello.GetReconnectToken()) {
		hello.ReconnectAttempt += c.hello.GetReconnectAttempt()
	}

	return clientOptions{hello: hello}
}

// token returns the reconnect token of the session's ServerHello.
func (c *client) token() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.mirror.ReconnectToken())
}

// open opens a session for player and starts applying its messages to a mirror.
func (h *harness) open(player string, opts clientOptions) *client {
	h.t.Helper()

	c, err := h.tryOpen(player, opts)
	require.NoError(h.t, err)

	// The hello says the server has the session, so sessions opened one after another are
	// registered in that order.
	require.Eventually(h.t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		return c.applied > 0 || c.err != nil
	}, 10*time.Second, time.Millisecond, "stream %s got no hello", c.id)

	return c
}

// openError opens a session that must fail, and returns the error its stream ends with.
func (h *harness) openError(player string, opts clientOptions) error {
	h.t.Helper()

	c, err := h.tryOpen(player, opts)
	if err != nil {
		return err
	}

	return c.ended()
}

// closeClients closes the idle connections of every client the test opened.
func (h *harness) closeClients() {
	h.exitsMu.Lock()
	defer h.exitsMu.Unlock()

	for _, tr := range h.transports {
		tr.CloseIdleConnections()
	}
}

func (h *harness) tryOpen(player string, opts clientOptions) (*client, error) {
	httpClient := opts.via

	if httpClient == nil {
		tr := h2cTransport(h.t, opts.window)

		h.exitsMu.Lock()
		h.transports = append(h.transports, tr)
		h.exitsMu.Unlock()

		httpClient = &http.Client{Transport: tr}
	}

	var protocol []connect.ClientOption
	if opts.protocol != nil {
		protocol = append(protocol, opts.protocol)
	}

	ctx, cancel := context.WithCancel(h.t.Context())
	h.t.Cleanup(cancel)

	hash := h.catalog.SchemaHash()
	hello := &worldv3.ClientHello{
		ProtocolEpoch: h.catalog.Epoch(), SchemaHash: hash[:], StreamEpoch: opts.lastStream,
	}

	if opts.hello != nil {
		hello = opts.hello
	}

	if opts.epoch != nil {
		hello.ProtocolEpoch = *opts.epoch
	}

	if opts.hash != nil {
		hello.SchemaHash = *opts.hash
	}

	id := strconv.FormatInt(h.streams.Add(1), 10)
	header := http.Header{}
	header.Set(testStreamIDHeader, id)

	if player != "" {
		header.Set(session.DevPlayerIDHeader, player)
	}

	sess, err := session.NewClient(httpClient, h.http.URL, protocol...).Open(ctx, hello, header)
	if err != nil {
		cancel()

		return nil, err
	}

	c := &client{
		t: h.t, h: h, id: id, sess: sess, mirror: worldsync.NewMirror(h.catalog), hello: hello, cancel: cancel,
		replies: make(map[uint64][]worldsync.Reply), done: make(chan struct{}),
	}

	go c.read()

	return c, nil
}

func h2cTransport(t *testing.T, window int) *http.Transport {
	t.Helper()

	tr := &http.Transport{Protocols: new(http.Protocols)}
	tr.Protocols.SetUnencryptedHTTP2(true)

	if window > 0 {
		tr.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: window}
	}

	t.Cleanup(tr.CloseIdleConnections)

	return tr
}

// read applies the stream's messages to the mirror until the stream ends.
func (c *client) read() {
	defer close(c.done)

	for {
		c.hold.Lock()
		c.hold.Unlock() //nolint:staticcheck // an empty critical section: wait while the test holds the reader

		msg, err := c.sess.Receive()
		if err != nil {
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()

			return
		}

		c.mu.Lock()

		if err := c.mirror.Apply(msg); err != nil {
			c.err = err
			c.mu.Unlock()

			return
		}

		c.applied++

		for _, reply := range c.mirror.Replies() {
			c.replies[reply.Seq] = append(c.replies[reply.Seq], reply)
		}

		for _, event := range c.mirror.Events() {
			if blob, ok := event.Value().(Blob); ok {
				c.blobs = append(c.blobs, blob.Number)
			}
		}

		c.mu.Unlock()
	}
}

// stall stops the client's reader after the message it is on, and returns the function that lets
// it go on.
func (c *client) stall() func() {
	c.hold.Lock()

	return c.hold.Unlock
}

func (c *client) put(seq uint64, value int64) {
	c.t.Helper()

	codec, err := wire.CodecFor[Put](c.h.catalog)
	require.NoError(c.t, err)

	require.NoError(c.t, c.sess.Send(seq, c.h.putID, codec.Append(nil, &Put{Value: value})))
}

// with runs f with the client's mirror and what it has collected, under the lock its reader
// takes.
func (c *client) with(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()

	f()
}

func (c *client) tickNow() world.TickNum {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.mirror.Tick()
}

func (c *client) ready() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.mirror.Ready()
}

func (c *client) repliesTo(seq uint64) []worldsync.Reply {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]worldsync.Reply(nil), c.replies[seq]...)
}

func (c *client) blobNumbers() []uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]uint64(nil), c.blobs...)
}

// ended waits for the stream to end and returns the error it ended with.
func (c *client) ended() error {
	c.t.Helper()

	select {
	case <-c.done:
	case <-time.After(10 * time.Second):
		require.FailNow(c.t, "the stream did not end", "stream %s", c.id)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return c.err
}

func (c *client) open() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// awaitTick waits until the client's mirror is at least at tick, which shows that the
// frames up to it arrived. A closed stream cannot make further progress.
func (c *client) awaitTick(tick world.TickNum) {
	c.t.Helper()

	require.Eventually(c.t, func() bool { return (c.ready() && c.tickNow() >= tick) || !c.open() },
		10*time.Second, time.Millisecond, "stream %s never reached tick %d", c.id, tick)

	c.mu.Lock()
	defer c.mu.Unlock()

	goodbye, _ := c.mirror.Goodbye()
	require.True(c.t, c.mirror.Ready() && c.mirror.Tick() >= tick,
		"stream %s closed before tick %d: tick=%d open=%t goodbye=%v error=%v",
		c.id, tick, c.mirror.Tick(), c.open(), goodbye, c.err)
}

// join waits for the session's baseline. The session reaches the server some time after the
// client opened it, so the tick loop is polled until it has attached it; no tick runs.
func (c *client) join() *client {
	c.t.Helper()

	require.Eventually(c.t, func() bool {
		c.h.poll()

		return c.ready() || !c.open()
	}, 10*time.Second, time.Millisecond, "stream %s got no baseline", c.id)
	require.True(c.t, c.ready(), "stream %s ended before its baseline", c.id)

	return c
}

func requireCode(t *testing.T, want connect.Code, err error) {
	t.Helper()

	require.Error(t, err)
	require.Equal(t, want, connect.CodeOf(err), "error: %v", err)
}

// requireStoppedReaderEnd checks how a stopped reader's stream ended once it reads again. If the
// handler was blocked in a write, the "lagged" status cannot pass the full flow-control window,
// so the forced teardown resets the stream. If the writer was still sending when the stream
// ended, the status fits in what is left of the window.
func requireStoppedReaderEnd(t *testing.T, err error) {
	t.Helper()

	if connect.CodeOf(err) == connect.CodeUnavailable {
		require.ErrorContains(t, err, "lagged")

		return
	}

	require.Equal(t, connect.CodeInternal, connect.CodeOf(err), "%v", err)
	require.ErrorContains(t, err, "INTERNAL_ERROR")
}

// requireNoGoroutineLeak waits for the goroutine count to come back to at most base.
func requireNoGoroutineLeak(t *testing.T, base int) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		n := runtime.NumGoroutine()
		if n <= base {
			return
		}

		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			buf = buf[:runtime.Stack(buf, true)]

			require.FailNow(t, "goroutines leaked", "%d goroutines, %d before:\n%s", n, base, buf)
		}

		time.Sleep(10 * time.Millisecond)
	}
}
