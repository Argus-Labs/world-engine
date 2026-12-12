package fullstack_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica/replicatest"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/examples/rampage/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

func playerName(i int) string { return fmt.Sprintf("player-%d", i) }

func playerIdentity(i int) cardinal.Identity { return cardinal.PlayerIdentity(playerName(i)) }

// inFlight is how far a player lets its sequence numbers run ahead of its oldest unanswered
// command: half of what the shard remembers (transport.DefaultDedupeWindow).
const inFlight = transport.DefaultDedupeWindow / 2

// -------------------------------------------------------------------------------------------------
// The commands of the game
// -------------------------------------------------------------------------------------------------

// order is one command as it travels: the type ID and the payload. durable is set for a command
// the game declared durable, whose reply waits for the journal.
type order struct {
	kind    string
	typeID  uint32
	payload []byte
	durable bool
}

// orders encodes the commands a player of the game sends: the arena's and combat's.
type orders struct {
	move    func(*arena.Move) order
	cast    func(*arena.Cast) order
	swing   func(*arena.Swing) order
	trip    func(*arena.Trip) order
	attack  func(*combat.AttackPlayerCommand) order
	inflict func(*combat.InflictStatusEffectCommand) order
}

func encoder[T any](tb testing.TB, catalog *wire.Catalog, durable map[reflect.Type]bool, kind string) func(*T) order {
	tb.Helper()

	codec, err := wire.CodecFor[T](catalog)
	require.NoError(tb, err)

	entry, ok := catalog.ByType(reflect.TypeFor[T]())
	require.True(tb, ok)

	return func(v *T) order {
		return order{kind: kind, typeID: entry.ID, payload: codec.Append(nil, v), durable: durable[entry.Type]}
	}
}

// durableCommands returns the command types the game declared durable, as the shard's schema
// says: what the transport reads them from.
func durableCommands(tb testing.TB) map[reflect.Type]bool {
	tb.Helper()

	shard, _ := setup{seats: 1}.build(tb)
	out := map[reflect.Type]bool{}

	for _, entry := range shard.Schema() {
		if entry.Kind == cardinal.KindCommand && entry.Durable {
			out[entry.Type] = true
		}
	}

	return out
}

func newOrders(tb testing.TB, catalog *wire.Catalog) *orders {
	tb.Helper()

	durable := durableCommands(tb)
	require.Equal(tb, map[reflect.Type]bool{reflect.TypeFor[arena.Cast](): true}, durable,
		"the tests count Cast as the game's one durable command")

	return &orders{
		move:    encoder[arena.Move](tb, catalog, durable, "move"),
		cast:    encoder[arena.Cast](tb, catalog, durable, "cast"),
		swing:   encoder[arena.Swing](tb, catalog, durable, "swing"),
		trip:    encoder[arena.Trip](tb, catalog, durable, "trip"),
		attack:  encoder[combat.AttackPlayerCommand](tb, catalog, durable, "attack"),
		inflict: encoder[combat.InflictStatusEffectCommand](tb, catalog, durable, "inflict"),
	}
}

// -------------------------------------------------------------------------------------------------
// A client
// -------------------------------------------------------------------------------------------------

// at names a tick of one stream epoch. A shard that was killed and started again may run a tick
// number twice, with different outcomes: the ticks its journal did not have are run anew.
type at struct {
	epoch uint64
	tick  cardinal.TickNum
}

// answer is one reply a player was sent. batched is set for a reply that came in a reply batch.
type answer struct {
	at      at
	code    cardinalv2.ReplyCode
	batched bool
}

// field is what the players of one test share: where the shard is, and what they keep track of
// together.
type field struct {
	catalog *wire.Catalog
	orders  *orders
	// url is the address of the process that serves the shard now. A test that starts another
	// process stores its address here, and the players find it when they reconnect.
	url atomic.Pointer[string]
	// until is the tick the players play to. While it is zero they play on.
	until atomic.Uint64
	// players is how many players there are, for a player that names another. Zero means sixteen.
	players int
	// chaos lets the players send Trip: player 0 sends one on its tripAt-th act, so that every
	// run with chaos aborts a tick, and every player may send more at random.
	chaos bool
	// calm keeps the players from the debug command that sets every mob alight at once, which is
	// a few hundred entities made in one tick: a benchmark wants ticks that are alike.
	calm bool
	// rough is set by a test that kills the shard: a session may then end in any way at any time.
	rough bool

	mu sync.Mutex
	// seen is the highest tick a session has applied under each stream epoch.
	seen map[uint64]cardinal.TickNum
}

// saw records that a session applied a tick under a stream epoch.
func (f *field) saw(epoch uint64, tick cardinal.TickNum) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.seen == nil {
		f.seen = map[uint64]cardinal.TickNum{}
	}

	f.seen[epoch] = max(f.seen[epoch], tick)
}

// highest returns the highest tick any session has applied under a stream epoch.
func (f *field) highest(epoch uint64) cardinal.TickNum {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.seen[epoch]
}

// player is one identity as a test plays it: its sessions, one after another or one replacing
// another, and what they received between them.
type player struct {
	t     testing.TB
	f     *field
	index int
	// sampleEvery, when above zero, makes every session keep what its mirror holds at the ticks
	// it divides.
	sampleEvery cardinal.TickNum
	// tape, when set, is given everything the player's sessions do and receive, in order.
	tape func(step string, message []byte)
	// r decides what the player does, and acts counts the times its mirror was ready to act on.
	// Only the goroutine that plays it uses them.
	r    *rand.Rand
	acts int

	mu sync.Mutex
	// seq is the last sequence number used. pending holds the commands with no reply yet, and
	// replies how many replies each command has had. durable is set for the numbers of durable
	// commands, and framed counts the replies a tick gave to one of them that came in a frame,
	// which a shard that holds them never sends.
	seq     uint64
	pending map[uint64]order
	replies map[uint64]int
	answers map[uint64]answer
	sent    map[string]int
	durable map[uint64]bool
	framed  int
	// samples is what the player's mirrors held at sampled ticks.
	samples map[at][]replicatest.State
	// epochs are the stream epochs the player's current session was told, in order, without
	// repeats, and last the highest tick its sessions applied under each. current is the session
	// the player opened last: a superseded session can still be applying frames the process
	// before sent, after the current one's hello from the next. backwards counts the times a
	// mirror was told an older stream epoch than the one it held, which no session may do.
	epochs    []uint64
	last      map[uint64]cardinal.TickNum
	current   *stream
	backwards int
	// token is the reconnect token the player's sessions were last told, and tokenEpoch the stream
	// epoch it came with.
	token      []byte
	tokenEpoch uint64
	greeted    bool
	// answered is what the player was answered from ticks in the sequence space the token names:
	// see evidence.
	answered evidence
	// spaces counts what a new stream epoch did to the player's sequence space.
	spaces spaces
	// timed makes the player keep how long each of its commands waited for its reply, from just
	// before it was sent to the reply being applied: in took for a command that is not durable, and
	// in tookDurable for one that is. sentAt holds the moment each unanswered command was first
	// sent.
	timed       bool
	sentAt      map[uint64]time.Time
	took        []time.Duration
	tookDurable []time.Duration

	transports []*http.Transport
	conns      []net.Conn
}

func newPlayer(tb testing.TB, f *field, index int) *player {
	tb.Helper()

	return &player{
		t: tb, f: f, index: index,
		r:       rand.New(rand.NewPCG(uint64(index), 0xf00d)),
		pending: map[uint64]order{}, replies: map[uint64]int{}, answers: map[uint64]answer{},
		sent: map[string]int{}, durable: map[uint64]bool{}, samples: map[at][]replicatest.State{},
		last: map[uint64]cardinal.TickNum{},
	}
}

// spaces counts what the hellos of a player told it of its sequence space.
type spaces struct {
	// kept counts the hellos under a new stream epoch that named the token the player held: the
	// shard started again and remembers the player's numbers.
	kept int
	// over counts the hellos that named another token than the player held, and overs keeps,
	// for each that came when the player had a reply from a tick in the space it held, what it
	// had been answered: see evidence.
	over  int
	overs []evidence
}

// evidence is what a player was answered from ticks in one sequence space: the reply to a durable
// command, or for each stream epoch the lowest tick a reply came from. A reply from a tick says
// that the tick ran a command of the space, so a shard that kept that tick and says the space is
// gone has forgotten a command it ran. A reply to a durable command is sent only once its tick is
// in the journal. A reply to another command may be of a tick that a kill took back, and says
// nothing about the journal until the test knows which ticks were kept.
type evidence struct {
	durable bool
	lowest  map[uint64]cardinal.TickNum
}

// add records a reply from a tick.
func (e *evidence) add(here at, durable bool) {
	e.durable = e.durable || durable

	if e.lowest == nil {
		e.lowest = map[uint64]cardinal.TickNum{}
	}

	if low, ok := e.lowest[here.epoch]; !ok || here.tick < low {
		e.lowest[here.epoch] = here.tick
	}
}

// kept reports whether a reply it records is of a tick the journal kept. limits says, for every
// stream epoch but the last, the last tick of it that the journal has.
func (e *evidence) kept(limits map[uint64]cardinal.TickNum) bool {
	if e.durable {
		return true
	}

	for epoch, low := range e.lowest {
		if limit, limited := limits[epoch]; !limited || low <= limit {
			return true
		}
	}

	return false
}

// told records the stream epoch and the reconnect token of a hello. The caller holds p.mu.
func (p *player) told(epoch uint64, token []byte) {
	if p.greeted {
		switch same := len(token) != 0 && bytes.Equal(p.token, token); {
		case same && epoch != p.tokenEpoch:
			p.spaces.kept++
		case !same:
			p.spaces.over++

			if p.answered.durable || len(p.answered.lowest) != 0 {
				p.spaces.overs = append(p.spaces.overs, p.answered)
			}

			p.answered = evidence{}
		}
	}

	p.greeted, p.token, p.tokenEpoch = true, bytes.Clone(token), epoch
}

// ranInATick reports whether a reply code is one a tick gives: the command ran, or was in a tick
// that failed. The others are the transport's own, for a command it did not let through.
func ranInATick(code cardinalv2.ReplyCode) bool {
	switch code {
	case cardinalv2.ReplyCode_REPLY_CODE_OK, cardinalv2.ReplyCode_REPLY_CODE_REJECTED,
		cardinalv2.ReplyCode_REPLY_CODE_INTERNAL, cardinalv2.ReplyCode_REPLY_CODE_UNHANDLED,
		cardinalv2.ReplyCode_REPLY_CODE_FORBIDDEN:
		return true
	case cardinalv2.ReplyCode_REPLY_CODE_UNSPECIFIED, cardinalv2.ReplyCode_REPLY_CODE_UNKNOWN,
		cardinalv2.ReplyCode_REPLY_CODE_MALFORMED, cardinalv2.ReplyCode_REPLY_CODE_THROTTLED,
		cardinalv2.ReplyCode_REPLY_CODE_EXPIRED:
		return false
	}

	return false
}

// stream is one session of a player: a stream, the mirror its messages are applied to, and the
// goroutine that reads it.
type stream struct {
	p      *player
	sess   *transport.ClientSession
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	mirror *replica.Mirror
	err    error
	// frames counts the tick frames this session has applied.
	frames int
	// greeted is set once the session's hello was applied.
	greeted bool
}

// open opens a session for the player. Its messages are applied to mirror, or to a new one.
func (p *player) open(mirror *replica.Mirror) (*stream, error) {
	tr := &http.Transport{Protocols: new(http.Protocols)}
	tr.Protocols.SetUnencryptedHTTP2(true)

	// The player keeps its connections, to close them when it leaves: a transport closes only the
	// ones it finds idle, and one whose stream has just ended may not be idle yet.
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			p.mu.Lock()
			p.conns = append(p.conns, conn)
			p.mu.Unlock()
		}

		return conn, err //nolint:wrapcheck // the dialer's own error
	}

	p.mu.Lock()
	p.transports = append(p.transports, tr)
	p.mu.Unlock()

	if mirror == nil {
		mirror = replica.NewMirror(p.f.catalog)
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

	sess, err := transport.NewClient(&http.Client{Transport: tr}, *p.f.url.Load()).Open(ctx, hello, header)
	if err != nil {
		cancel()

		return nil, err //nolint:wrapcheck // the caller reads the code off it
	}

	if p.tape != nil {
		p.tape("connect", nil)
	}

	l := &stream{p: p, sess: sess, cancel: cancel, done: make(chan struct{}), mirror: mirror}

	p.mu.Lock()
	p.current = l
	p.mu.Unlock()

	go l.read()

	return l, nil
}

// read applies the stream's messages until the stream ends.
func (l *stream) read() {
	defer close(l.done)
	defer l.cancel()

	for {
		msg, err := l.sess.Receive()
		if err == nil {
			err = l.apply(msg)
		}

		if err != nil {
			l.mu.Lock()
			l.err = err
			l.mu.Unlock()

			if l.p.tape != nil {
				l.p.tape("close", nil)
			}

			return
		}
	}
}

func (l *stream) apply(msg []byte) error {
	p := l.p

	l.mu.Lock()
	defer l.mu.Unlock()

	before := l.mirror.Tick()
	held, had := l.mirror.StreamEpoch()

	if err := l.mirror.Apply(msg); err != nil {
		return err //nolint:wrapcheck // the mirror's own error
	}

	if p.tape != nil {
		p.tape("recv", slices.Clone(msg))
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	epoch, ok := l.mirror.StreamEpoch()
	if ok && had && epoch < held {
		p.backwards++
	}

	if ok && l == p.current && (len(p.epochs) == 0 || p.epochs[len(p.epochs)-1] != epoch) {
		p.epochs = append(p.epochs, epoch)
	}

	// The first message of a stream is its hello.
	if !l.greeted {
		l.greeted = true

		p.told(epoch, l.mirror.ReconnectToken())
	}

	// The replies are read after every message: a frame's, and a reply batch's, which carries the
	// replies to durable commands outside the frames and leaves the tick where it is. A hello and
	// a baseline bring none.
	tick := l.mirror.Tick()
	here := at{epoch: epoch, tick: tick}

	for _, reply := range l.mirror.Replies() {
		p.reply(reply, here)
	}

	// Only a baseline and a frame move the mirror's tick forward. A hello leaves it, or, when the
	// stream epoch is new, takes it back to zero.
	if tick <= before {
		return nil
	}

	l.frames++

	if !l.mirror.Ready() {
		return nil
	}

	p.last[epoch] = max(p.last[epoch], tick)

	p.f.saw(epoch, tick)

	if p.sampleEvery > 0 && tick%p.sampleEvery == 0 {
		p.samples[here] = append(p.samples[here], replicatest.Held(l.mirror, p.f.catalog))
	}

	return nil
}

// reply takes the reply to one of the player's commands, which came in the frame of the tick here
// names or in a reply batch. A reply of a batch names the tick that answered its command itself:
// by the time the journal has that tick, the session may be at a later one. The caller holds p.mu.
func (p *player) reply(reply replica.Reply, here at) {
	if reply.Tick != 0 {
		here.tick = reply.Tick
	} else if p.durable[reply.Seq] && ranInATick(reply.Code) {
		// What a tick answered a durable command with travels in a batch, once the tick is in the
		// journal, and in no frame.
		p.framed++
	}

	p.replies[reply.Seq]++
	p.answers[reply.Seq] = answer{at: here, code: reply.Code, batched: reply.Tick != 0}

	if ranInATick(reply.Code) {
		p.answered.add(here, p.durable[reply.Seq])
	}

	if sent, timed := p.sentAt[reply.Seq]; timed {
		took := time.Since(sent)
		if p.durable[reply.Seq] {
			p.tookDurable = append(p.tookDurable, took)
		} else {
			p.took = append(p.took, took)
		}

		delete(p.sentAt, reply.Seq)
	}

	delete(p.pending, reply.Seq)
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
func (l *stream) live() bool { return l.applied() >= 2 }

// held returns what the session's mirror holds.
func (l *stream) held() replicatest.State {
	l.mu.Lock()
	defer l.mu.Unlock()

	return replicatest.Held(l.mirror, l.p.f.catalog)
}

func (l *stream) open() bool {
	select {
	case <-l.done:
		return false
	default:
		return true
	}
}

// ended waits for the stream to end and returns what it ended with.
func (l *stream) ended() error {
	select {
	case <-l.done:
	case <-time.After(60 * time.Second):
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

// send sends a new command on a session.
func (p *player) send(l *stream, o order) {
	p.mu.Lock()
	p.seq++
	seq := p.seq
	p.pending[seq] = o
	p.sent[o.kind]++
	p.durable[seq] = o.durable

	if p.timed {
		if p.sentAt == nil {
			p.sentAt = map[uint64]time.Time{}
		}

		p.sentAt[seq] = time.Now()
	}
	p.mu.Unlock()

	// A send that fails found the stream over: the command stays pending and goes out again on
	// the next session.
	_ = l.sess.Send(seq, o.typeID, o.payload)
}

// resend sends again, on l, every command that has had no reply: the sessions they were sent on
// may have ended before the command arrived or before its reply did.
func (p *player) resend(l *stream) {
	p.mu.Lock()
	again := maps.Clone(p.pending)
	p.mu.Unlock()

	for _, seq := range slices.Sorted(maps.Keys(again)) {
		_ = l.sess.Send(seq, again[seq].typeID, again[seq].payload)
	}
}

func (p *player) unanswered() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.pending)
}

// room reports whether the player may send another command: see inFlight. What a client must
// bound is how far its numbers run ahead of its oldest unanswered command, not how many commands
// it has unanswered.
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

// closeIdle closes the connections of every session the player opened. It is for a player whose
// sessions have ended.
func (p *player) closeIdle() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, tr := range p.transports {
		tr.CloseIdleConnections()
	}

	for _, conn := range p.conns {
		_ = conn.Close()
	}

	p.transports, p.conns = nil, nil
}

// -------------------------------------------------------------------------------------------------
// What a player does
// -------------------------------------------------------------------------------------------------

// tripAt is the act on which player 0 of a field with chaos sends its deliberate Trip: late
// enough that its session has seen the arena, early enough for the shortest run.
const tripAt = 20

// act decides, from what the player's mirror shows, what the player does now, as a client of the
// game would: it fights the mob nearest to its hero. It returns false when it does nothing.
func (p *player) act(l *stream) (order, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	m, o := l.mirror, p.f.orders
	if !m.Ready() {
		return order{}, false
	}

	// The deliberate Trip: the random ones below are rare enough that a whole run can send none.
	if p.acts++; p.f.chaos && p.index == 0 && p.acts == tripAt {
		return o.trip(&arena.Trip{}), true
	}

	// The player's own hero is the one row of the Owner table it is sent.
	var hero cardinal.Entity

	for e := range replica.All[arena.Hero](m) {
		hero = e

		break
	}

	here, _ := replica.Get[combat.Position](m, hero)

	var (
		target cardinal.Entity
		aim    combat.Position
		near   = math.Inf(1)
		count  int
		random cardinal.Entity
	)

	for mob := range replica.All[combat.EnemyTag](m) {
		pos, ok := replica.Get[combat.Position](m, mob)
		if !ok {
			continue
		}

		if d := math.Hypot(pos.X-here.X, pos.Y-here.Y); d < near {
			target, aim, near = mob, pos, d
		}

		// One of the mobs, each as likely as another.
		if count++; p.r.IntN(count) == 0 {
			random = mob
		}
	}

	switch roll := p.r.IntN(100); {
	case roll < 40:
		// Mostly at what is nearest, sometimes at anything, which is often too far.
		if p.r.IntN(6) == 0 {
			target = random
		}

		return o.cast(&arena.Cast{Slot: p.r.Uint32N(arena.CastSlots), Target: target}), true
	case roll < 58:
		return o.swing(&arena.Swing{X: aim.X - here.X, Y: aim.Y - here.Y, Thrust: p.r.IntN(3) == 0}), true
	case roll < 68:
		// Toward the middle more often than not, so that the heroes stay where the mobs are.
		x, y := p.r.Float64()*2-1, p.r.Float64()*2-1
		if p.r.IntN(2) == 0 {
			x, y = -here.X, -here.Y
		}

		return o.move(&arena.Move{X: x, Y: y}), true
	case roll < 71:
		others := p.f.players
		if others == 0 {
			others = 16
		}

		return o.attack(&combat.AttackPlayerCommand{TargetNickname: playerName(p.r.IntN(others)), Damage: 20}), true
	case roll < 73:
		cmd := combat.InflictStatusEffectCommand{
			Target: target, StatusKind: combat.StatusKindBurning, DurationSeconds: 1.5, DPS: 8,
			StackBehavior: combat.StackBehaviorStack,
		}

		switch pick := p.r.IntN(8); {
		case pick == 0 && !p.f.calm:
			cmd.Target, cmd.TargetSelector = 0, "all_mobs"
		case pick == 1:
			cmd.StatusKind = "no such status"
		}

		return o.inflict(&cmd), true
	case roll < 75:
		// What a client must not be able to do: a hook that is not there, a direction that is not
		// a number, a swing at nothing, a cast at a hero.
		switch p.r.IntN(4) {
		case 0:
			return o.cast(&arena.Cast{Slot: 99, Target: target}), true
		case 1:
			return o.move(&arena.Move{X: math.NaN(), Y: 1}), true
		case 2:
			return o.swing(&arena.Swing{}), true
		default:
			return o.cast(&arena.Cast{Target: hero}), true
		}
	case p.f.chaos && roll == 99 && p.r.IntN(20) == 0:
		return o.trip(&arena.Trip{}), true
	}

	return order{}, false
}

// behaviour is how a player treats its session.
type behaviour int

const (
	// steady keeps one session.
	steady behaviour = iota
	// reconnecting drops its session from time to time and opens another.
	reconnecting
	// superseding opens a second session while the first is open, as a second device would.
	superseding
)

// played is what one player's run through a test came to.
type played struct {
	final                  *stream
	reconnects, supersedes int
	// unexpected counts the sessions that ended without the player meaning to lose them: the
	// shard may find any client lagging on a busy machine, and a shard that is killed ends them
	// all.
	unexpected int
	sessions   int
}

// play plays one player until its session has seen the tick the field says to play to. Once per frame it has applied it
// decides what to do, and it treats its session as how says. It returns with one open session and
// every command answered.
func (p *player) play(how behaviour) played {
	var out played

	l := p.reopen(nil)
	out.sessions++

	// A session lives for as many frames as its client has read, not for as many ticks as the
	// shard has run: a client that is behind, on a busy machine, would otherwise leave each of
	// its sessions before it had read the replies it came back for. The first session's life
	// differs by player, so that they do not all leave at once.
	const every = 150

	life := every/2 + p.index*7
	acted := 0

	for {
		if !l.open() {
			out.unexpected++
			l = p.reopen(l)
			out.sessions++
			acted = 0

			continue
		}

		if until := p.f.until.Load(); until > 0 && uint64(l.tick()) >= until {
			break
		}

		frames := l.applied()

		if frames > acted && p.room() {
			acted = frames

			if o, ok := p.act(l); ok {
				p.send(l, o)
			}
		}

		if frames >= life {
			life = every

			switch how {
			case steady:
			case reconnecting:
				l.close()
				l = p.reopen(l)
				out.reconnects++
				out.sessions++
				acted = 0
			case superseding:
				var replaced bool

				if l, replaced = p.supersede(l); replaced {
					out.supersedes++
				} else {
					out.unexpected++
				}

				out.sessions++
				acted = 0
			}
		}

		// The pace of a client that looks at its mirror about once a millisecond. Nothing waits
		// on it.
		time.Sleep(time.Millisecond)
	}

	out.final, out.unexpected = p.settle(l, out.unexpected)

	return out
}

// settle waits until every command of the player is answered, on a session that is open and
// receiving frames, and returns that session.
func (p *player) settle(l *stream, unexpected int) (*stream, int) {
	deadline := time.Now().Add(2 * time.Minute)

	for p.unanswered() > 0 || !l.live() {
		if !l.open() {
			unexpected++
			l = p.reopen(l)
		}

		require.False(p.t, time.Now().After(deadline),
			"player %d: commands %v were never answered; its session is at tick %d",
			p.index, p.waiting(), l.tick())
		time.Sleep(2 * time.Millisecond)
	}

	return l, unexpected
}

// reopen opens a session after old has ended, on old's mirror, as a client that reconnects does,
// and sends the unanswered commands again. With no old session it opens the player's first. It
// tries until the shard answers: the shard may be a process that is being started.
func (p *player) reopen(old *stream) *stream {
	var mirror *replica.Mirror

	if old != nil {
		<-old.done

		old.mu.Lock()
		mirror = old.mirror
		old.mu.Unlock()
	}

	var (
		l   *stream
		err error
	)

	require.Eventually(p.t, func() bool {
		l, err = p.open(mirror)

		return err == nil
	}, 3*time.Minute, 5*time.Millisecond, "player %d could not connect: %v", p.index, err)

	p.resend(l)

	return l
}

// supersede opens a second session for the player while old is open. The shard ends old, and
// replaced reports that it ended it for that. The second session is of the same instance of the
// client: the player names its sequence space on the second session too.
func (p *player) supersede(old *stream) (*stream, bool) {
	l, err := p.open(nil)
	if err != nil {
		// The shard is not there, which only a test that kills it lets pass.
		require.True(p.t, p.f.rough, "player %d could not open a second session: %v", p.index, err)

		old.close()

		return p.reopen(old), false
	}

	replaced := false

	// Only once the old stream is over does the player know which replies it got. It was replaced,
	// unless the shard had found it lagging first, as a host under load may find any client: then
	// that is what it was told. A stream that was reset, and told nothing, fails the test, unless
	// the test kills the shard.
	switch err := old.ended(); {
	case connect.CodeOf(err) == connect.CodeAborted:
		replaced = true
	case p.f.rough:
	default:
		require.Equal(p.t, connect.CodeUnavailable, connect.CodeOf(err), "player %d: %v", p.index, err)
		require.ErrorContains(p.t, err, "lagged")
	}

	p.resend(l)

	return l, replaced
}
