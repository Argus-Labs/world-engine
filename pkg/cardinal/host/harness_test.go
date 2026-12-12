package host_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica/replicatest"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/examples/rampage/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// -------------------------------------------------------------------------------------------------
// The game: Rampage's combat, with players to hit
// -------------------------------------------------------------------------------------------------

// heroHP is more damage than any test deals: a hero that died would stop taking hits.
const heroHP = 1 << 40

// SeedPlayers is the Init system that gives the combat example a starting state: Count players,
// each owned by the identity of the client that will play it, and the debug commands switched on.
type SeedPlayers struct {
	Count int

	Entities cardinal.Entities
	Tags     cardinal.Write[combat.PlayerTag]
	Health   cardinal.Write[combat.Health]
	Position cardinal.Write[combat.Position]
	Velocity cardinal.Write[combat.Velocity]
	Metric   cardinal.Write[combat.Metric]
	Stats    cardinal.Write[combat.Stats]
	Flags    cardinal.WriteSingleton[combat.DebugFlags]
}

// Run implements the system.
func (s SeedPlayers) Run(cardinal.Tick) {
	s.Flags.Set(combat.DebugFlags{EnableDebugCommands: true})

	for i := range s.Count {
		owner := playerIdentity(i)
		e := s.Entities.Spawn(owner)

		s.Tags.Set(e, combat.PlayerTag{Owner: owner, Nickname: heroName(i)})
		s.Health.Set(e, combat.Health{HP: heroHP, MaxHP: heroHP, BaseMaxHP: heroHP})
		s.Position.Set(e, combat.Position{X: float64(i)})
		s.Velocity.Set(e, combat.Velocity{})
		s.Metric.Set(e, combat.Metric{})
		s.Stats.Set(
			e,
			combat.Stats{Power: 100, OffensivePotency: 100, SupportivePotency: 100, DamageDealtMultiplier: 1},
		)
	}
}

func playerName(i int) string { return fmt.Sprintf("player-%d", i) }
func heroName(i int) string   { return fmt.Sprintf("Hero%d", i) }

func playerIdentity(i int) cardinal.Identity { return cardinal.PlayerIdentity(playerName(i)) }

// game returns the modules of the test game: combat, its projectile stub, the seed, and whatever
// a test adds.
func game(players int, extra ...cardinal.ModuleDef) []cardinal.ModuleDef {
	mods := []cardinal.ModuleDef{
		combat.Module(combat.Config{}),
		combat.ProjectileStub(),
		cardinal.Module("seed", cardinal.Init(SeedPlayers{Count: players})),
	}

	return append(mods, extra...)
}

// gameLock returns the wire lock of a game: combat's own lock, grown by what the extra modules
// declare, the way `world gen` grows a game's lock when a module is added to it.
func gameLock(mods []cardinal.ModuleDef) (string, error) {
	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mods...)
	if err != nil {
		return "", fmt.Errorf("build the test game: %w", err)
	}

	schema, err := wire.Reflect(shard.Schema())
	if err != nil {
		return "", fmt.Errorf("reflect the test game: %w", err)
	}

	lock, err := wire.ParseLock(combat.WireLock())
	if err != nil {
		return "", fmt.Errorf("parse combat's lock: %w", err)
	}

	grown, findings := lock.Update(schema)
	if wire.Breaking(findings) {
		return "", fmt.Errorf("the test game breaks combat's lock: %v", findings)
	}

	return string(grown.Format()), nil
}

func lockFor(tb testing.TB, mods []cardinal.ModuleDef) string {
	tb.Helper()

	lock, err := gameLock(mods)
	require.NoError(tb, err)

	return lock
}

// -------------------------------------------------------------------------------------------------
// A running host
// -------------------------------------------------------------------------------------------------

// testTickRate is fast, so that a test covers thousands of ticks in seconds.
const testTickRate = 400

// running is a host being served by a test.
type running struct {
	t      testing.TB
	host   *host.Host
	url    string
	cancel context.CancelFunc
	done   chan error
	once   sync.Once
	err    error
	// now, when a test sets it, returns the last tick the shard has run.
	now func() cardinal.TickNum
}

// options returns the options of a test host on dir.
func options(tb testing.TB, dir string, mods []cardinal.ModuleDef) host.Options {
	tb.Helper()

	return host.Options{
		Project:          "test",
		ShardID:          "one",
		TickRate:         testTickRate,
		Listen:           "127.0.0.1:0",
		ManagementListen: "127.0.0.1:0", // Used when a test sets Debug. No test binds the default.
		JournalDir:       dir,
		Lock:             lockFor(tb, mods),
		Codecs:           combat.WireCodecs(),
		Authenticator:    transport.DevAuthenticator{},
		Log:              zerolog.New(zerolog.NewTestWriter(tb)).Level(zerolog.WarnLevel),
	}
}

// boot boots a host. The test starts it, or closes it.
func boot(tb testing.TB, opts host.Options, mods []cardinal.ModuleDef) *running {
	tb.Helper()

	h, err := host.New(opts, mods...)
	require.NoError(tb, err)

	return &running{t: tb, host: h, url: "http://" + h.Addr().String(), done: make(chan error, 1)}
}

// start serves a booted host until the test stops it or ends.
func (r *running) start() *running {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel

	go func() { r.done <- r.host.Serve(ctx) }()

	r.t.Cleanup(func() { _ = r.stop() })

	return r
}

// serve boots a host and serves it until the test stops it or ends.
func serve(tb testing.TB, opts host.Options, mods []cardinal.ModuleDef) *running {
	tb.Helper()

	return boot(tb, opts, mods).start()
}

// stopped waits for the host to stop by itself, and returns what Serve returned.
func (r *running) stopped(within time.Duration) (error, bool) {
	select {
	case err := <-r.done:
		r.once.Do(func() { r.err = err })

		return r.err, true
	case <-time.After(within):
		return nil, false
	}
}

// stop shuts the host down and returns what Serve returned.
func (r *running) stop() error {
	r.once.Do(func() {
		r.cancel()

		select {
		case r.err = <-r.done:
		case <-time.After(60 * time.Second):
			r.err = errors.New("the host did not stop")
		}
	})

	return r.err
}

// -------------------------------------------------------------------------------------------------
// A client
// -------------------------------------------------------------------------------------------------

// player is one identity as a test plays it: its sessions, one after another or one replacing
// another, and what they received between them.
type player struct {
	t       testing.TB
	index   int
	url     string
	catalog *wire.Catalog
	// window, when above zero, is the HTTP/2 flow-control window of the player's streams.
	window int
	// sampleEvery, when above zero, makes every session keep what its mirror holds at the ticks
	// it divides.
	sampleEvery cardinal.TickNum
	// hero is the index of the hero the player hits: its own, unless a test says otherwise.
	hero int
	// eachMessage, when set, is called by a session's reader after every message it has applied.
	eachMessage func(*stream)

	attackID uint32
	attack   wire.Codec[combat.AttackPlayerCommand]
	// depositID and deposits are of the durable command, in a game that has the vault module.
	depositID uint32
	deposits  wire.Codec[Deposit]

	mu sync.Mutex
	// seq is the last sequence number used. pending holds the commands with no reply yet, and
	// replies how many replies each command has had.
	seq     uint64
	pending map[uint64]sent
	replies map[uint64]int
	codes   map[cardinalv2.ReplyCode]int
	// slips holds the durable commands the player sent: the slip each of them deposits.
	slips map[uint64]int64
	// told holds how each command was last answered.
	told map[uint64]told
	// samples is what the player's mirrors held at sampled ticks.
	samples map[cardinal.TickNum][]replicatest.State
	// epochs are the stream epochs the player's sessions were told, in order, without repeats.
	epochs []uint64
	// token is the reconnect token the player's sessions were last told, and tokenEpoch the stream
	// epoch it came with. The player is one instance of a client: every hello of its names them.
	token      []byte
	tokenEpoch uint64
	greeted    bool
	// settled is the sequence number up to which settle has checked the replies and forgotten
	// them, and late counts the replies that came for a command at or below it.
	settled uint64
	late    int
	// unread is the sequence number up to which the player's identity sent commands whose replies
	// nobody waited for. Such a reply may still come, on whatever session the identity has when
	// its command runs, and is not counted.
	unread uint64

	transports []*http.Transport
	conns      []net.Conn
}

// sent is a command a player sent.
type sent struct {
	typeID  uint32
	payload []byte
}

// told is how a command was answered: the tick the reply was of, and whether the reply came in a
// reply batch, as the reply to a durable command does, or in the frame of that tick.
type told struct {
	tick  cardinal.TickNum
	batch bool
}

func newPlayer(tb testing.TB, index int, url string, catalog *wire.Catalog) *player {
	tb.Helper()

	entry, ok := catalog.ByName("combat.AttackPlayerCommand")
	require.True(tb, ok)

	codec, err := wire.CodecFor[combat.AttackPlayerCommand](catalog)
	require.NoError(tb, err)

	p := &player{
		t: tb, index: index, url: url, catalog: catalog, hero: index,
		attackID: entry.ID, attack: codec,
		pending: map[uint64]sent{}, replies: map[uint64]int{}, codes: make(map[cardinalv2.ReplyCode]int),
		slips: map[uint64]int64{}, told: map[uint64]told{},
		samples: map[cardinal.TickNum][]replicatest.State{},
	}

	if deposit, has := catalog.ByName("vault.Deposit"); has {
		p.depositID = deposit.ID

		p.deposits, err = wire.CodecFor[Deposit](catalog)
		require.NoError(tb, err)
	}

	return p
}

// stream is one session of a player: a stream, the mirror its messages are applied to, and the
// goroutine that reads it.
type stream struct {
	p      *player
	sess   *transport.ClientSession
	cancel context.CancelFunc
	done   chan struct{}
	// hold stops the reader while a test holds it.
	hold sync.Mutex

	mu     sync.Mutex
	mirror *replica.Mirror
	err    error
	// frames counts the tick frames this session has applied.
	frames int
	// greeted is set once the session has applied its hello.
	greeted bool
}

// open opens a session for the player. Its messages are applied to mirror, or to a new one.
func (p *player) open(mirror *replica.Mirror) (*stream, error) {
	tr := &http.Transport{Protocols: new(http.Protocols)}
	tr.Protocols.SetUnencryptedHTTP2(true)

	if p.window > 0 {
		tr.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: p.window}
	}

	// The player keeps its connections, to cut them (sever) and to close them when it leaves: a
	// transport closes only the ones it finds idle, and one whose stream has just ended may not
	// be idle yet.
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			p.mu.Lock()
			p.conns = append(p.conns, conn)
			p.mu.Unlock()
		}

		return conn, err
	}

	p.mu.Lock()
	p.transports = append(p.transports, tr)
	p.mu.Unlock()

	if mirror == nil {
		mirror = replica.NewMirror(p.catalog)
	}

	ctx, cancel := context.WithCancel(context.Background())

	hello := mirror.Hello()

	// The player is one instance of a client, whichever mirror a session of its is given: a
	// second session, on a mirror that has seen no hello, names the space the first counts in.
	p.mu.Lock()
	if p.greeted {
		hello.StreamEpoch, hello.ReconnectToken = p.tokenEpoch, bytes.Clone(p.token)
	}
	p.mu.Unlock()

	header := http.Header{}
	header.Set(transport.DevPlayerIDHeader, playerName(p.index))

	sess, err := transport.NewClient(&http.Client{Transport: tr}, p.url).Open(ctx, hello, header)
	if err != nil {
		cancel()

		return nil, err
	}

	l := &stream{p: p, sess: sess, cancel: cancel, done: make(chan struct{}), mirror: mirror}

	go l.read()

	return l, nil
}

// read applies the stream's messages until the stream ends.
func (l *stream) read() {
	defer close(l.done)
	defer l.cancel()

	for {
		l.hold.Lock()
		l.hold.Unlock() //nolint:staticcheck // an empty critical section: wait while the test holds the reader

		msg, err := l.sess.Receive()
		if err != nil {
			l.mu.Lock()
			l.err = err
			l.mu.Unlock()

			return
		}

		if err := l.apply(msg); err != nil {
			l.mu.Lock()
			l.err = err
			l.mu.Unlock()

			return
		}

		if l.p.eachMessage != nil {
			l.p.eachMessage(l)
		}
	}
}

func (l *stream) apply(msg []byte) error {
	p := l.p

	l.mu.Lock()
	defer l.mu.Unlock()

	before := l.mirror.Tick()

	if err := l.mirror.Apply(msg); err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	epoch, ok := l.mirror.StreamEpoch()
	if ok && (len(p.epochs) == 0 || p.epochs[len(p.epochs)-1] != epoch) {
		p.epochs = append(p.epochs, epoch)
	}

	// The first message of a stream is its hello.
	if !l.greeted {
		l.greeted = true
		p.token, p.tokenEpoch, p.greeted = bytes.Clone(l.mirror.ReconnectToken()), epoch, true
	}

	// Only a baseline and a frame move the mirror's tick forward. A hello leaves it, or, when the
	// stream epoch is new, takes it back to zero.
	moved := l.mirror.Tick() > before
	if moved {
		l.frames++
	}

	// The replies are read after every message, and not only when the tick moved: the replies to
	// durable commands come in a reply batch, which leaves the tick where it is. A hello and a
	// baseline leave the mirror with no replies.
	for _, reply := range l.mirror.Replies() {
		if reply.Seq <= p.unread {
			continue
		}

		if reply.Seq <= p.settled {
			p.late++

			continue
		}

		p.replies[reply.Seq]++
		p.codes[reply.Code]++

		// A reply of a frame is of the frame's tick, or was given without one. A reply of a batch
		// says which tick answered it.
		if reply.Tick != 0 {
			p.told[reply.Seq] = told{tick: reply.Tick, batch: true}
		} else {
			p.told[reply.Seq] = told{tick: l.mirror.Tick()}
		}

		delete(p.pending, reply.Seq)
	}

	if tick := l.mirror.Tick(); moved && l.mirror.Ready() && p.sampleEvery > 0 && tick%p.sampleEvery == 0 {
		p.samples[tick] = append(p.samples[tick], replicatest.Held(l.mirror, p.catalog))
	}

	return nil
}

// tick returns the tick the session's mirror is at, or zero before its baseline.
func (l *stream) tick() cardinal.TickNum {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.mirror.Ready() {
		return 0
	}

	return l.mirror.Tick()
}

// applied returns how many frames the session has applied, its baseline among them.
func (l *stream) applied() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.frames
}

// live reports whether the session has had frames of its own: its baseline, and a tick after it.
// A session that has only just opened may not be known to the tick loop yet.
func (l *stream) live() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.frames >= 2
}

// held returns what the session's mirror holds.
func (l *stream) held() replicatest.State {
	l.mu.Lock()
	defer l.mu.Unlock()

	return replicatest.Held(l.mirror, l.p.catalog)
}

func (l *stream) open() bool {
	select {
	case <-l.done:
		return false
	default:
		return true
	}
}

// endsWithin waits for the stream to end, and reports whether it did in time.
func (l *stream) endsWithin(d time.Duration) bool {
	select {
	case <-l.done:
		return true
	case <-time.After(d):
		return false
	}
}

// ended waits for the stream to end and returns what it ended with.
func (l *stream) ended() error {
	select {
	case <-l.done:
	case <-time.After(30 * time.Second):
		require.FailNow(l.p.t, "a stream did not end", "player %d", l.p.index)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	return l.err
}

// close ends the session from the client's side and waits for its reader.
func (l *stream) close() {
	l.cancel()
	<-l.done
}

// hit sends a new command: the player hits its own hero.
func (p *player) hit(l *stream) {
	p.mu.Lock()
	p.seq++
	seq := p.seq
	payload := p.attack.Append(nil, &combat.AttackPlayerCommand{TargetNickname: heroName(p.hero), Damage: 1})
	p.pending[seq] = sent{typeID: p.attackID, payload: payload}
	p.mu.Unlock()

	// A send that fails found the stream over: the command stays pending and goes out again on
	// the next session.
	_ = l.sess.Send(seq, p.attackID, payload)
}

// deposit sends a new durable command: a deposit under a slip no other command has.
func (p *player) deposit(l *stream) {
	p.mu.Lock()
	p.seq++
	seq := p.seq
	slip := int64(p.index)<<32 | int64(seq)
	payload := p.deposits.Append(nil, &Deposit{Slip: slip})
	p.pending[seq] = sent{typeID: p.depositID, payload: payload}
	p.slips[seq] = slip
	p.mu.Unlock()

	_ = l.sess.Send(seq, p.depositID, payload)
}

// resend sends again, on l, every command that has had no reply: the sessions they were sent on
// may have ended before the command arrived or before its reply did.
func (p *player) resend(l *stream) {
	p.mu.Lock()

	again := make(map[uint64]sent, len(p.pending))
	maps.Copy(again, p.pending)
	p.mu.Unlock()

	for seq, command := range again {
		_ = l.sess.Send(seq, command.typeID, command.payload)
	}
}

// answered returns how many of the player's commands have had a reply.
func (p *player) answered() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.replies)
}

// answers returns how many replies the command with seq has had.
func (p *player) answers(seq uint64) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.replies[seq]
}

func (p *player) unanswered() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.pending)
}

// room reports whether the player may send another command. The shard tells a repeated command
// from a new one by its number, and remembers a window of numbers
// (transport.DefaultDedupeWindow): a command that far below the highest number it has seen is
// dropped without a reply, since whether it ran is forgotten. What a client must bound is
// therefore how far its numbers run ahead of its oldest unanswered command, not how many
// commands it has unanswered: one command that stays unanswered across a few sessions falls out
// of the window while every later one is answered. The player keeps to half the window.
func (p *player) room() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	oldest := p.seq + 1
	for seq := range p.pending {
		oldest = min(oldest, seq)
	}

	return p.seq+1-oldest < inFlight
}

// waiting returns the sequence numbers of the commands with no reply yet, in order.
func (p *player) waiting() []uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Sorted(maps.Keys(p.pending))
}

// sent returns the last sequence number the player used.
func (p *player) sent() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.seq
}

// settle checks that every command the player has sent was answered, once, and forgets the
// replies: a player that plays for an hour would otherwise remember millions. A reply that comes
// for one of these commands after this is counted as late, and the next settle reports it.
func (p *player) settle() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.late > 0 {
		return fmt.Errorf("player %d: %d replies for commands that had been answered", p.index, p.late)
	}

	if len(p.pending) > 0 {
		return fmt.Errorf("player %d: %d commands have no reply", p.index, len(p.pending))
	}

	for seq := p.settled + 1; seq <= p.seq; seq++ {
		if n := p.replies[seq]; n != 1 {
			return fmt.Errorf("player %d: command %d has %d replies", p.index, seq, n)
		}
	}

	clear(p.replies)
	clear(p.told)
	clear(p.slips)
	p.settled = p.seq

	return nil
}

// sever cuts the player's connections under its sessions, as a network that went away would:
// nothing is said to the shard.
func (p *player) sever() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, conn := range p.conns {
		_ = conn.Close()
	}

	p.conns = nil
}

// closeIdle closes the connections of every session the player opened. It is for a player whose
// sessions have ended.
func (p *player) closeIdle() {
	p.mu.Lock()

	for _, tr := range p.transports {
		tr.CloseIdleConnections()
	}

	p.transports = nil
	p.mu.Unlock()

	p.sever()
}

// -------------------------------------------------------------------------------------------------
// Checks
// -------------------------------------------------------------------------------------------------

func requireCode(tb testing.TB, want connect.Code, err error) {
	tb.Helper()

	require.Error(tb, err)
	require.Equal(tb, want, connect.CodeOf(err), "error: %v", err)
}

// requireNoGoroutineLeak waits for the goroutine count to come back to at most base.
func requireNoGoroutineLeak(tb testing.TB, base int) {
	tb.Helper()

	deadline := time.Now().Add(15 * time.Second)

	for {
		n := runtime.NumGoroutine()
		if n <= base {
			return
		}

		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			buf = buf[:runtime.Stack(buf, true)]

			require.FailNow(tb, "goroutines leaked", "%d goroutines, %d before:\n%s", n, base, buf)
		}

		time.Sleep(10 * time.Millisecond)
	}
}
