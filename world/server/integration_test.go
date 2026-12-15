package server_test

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/replica"
	"github.com/argus-labs/world-engine/world/replica/replicatest"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"
)

// reference is a Link that reads, straight from the shard on the tick loop's goroutine, what each
// player is entitled to see: at the sampled ticks and when the shard stops.
type reference struct {
	catalog     *wire.Catalog
	players     int
	sampleEvery world.TickNum

	mu      sync.Mutex
	shard   *world.World
	samples map[world.TickNum][]replicatest.State
	// recovered is what the players may see of the state the shard came back with, at tick
	// recoveredAt, and final what they may see of the state it stopped with.
	recovered   []replicatest.State
	recoveredAt world.TickNum
	final       []replicatest.State
	last        world.TickNum
}

var _ server.Link = (*reference)(nil)

func (r *reference) visible() []replicatest.State {
	out := make([]replicatest.State, r.players)
	for i := range out {
		out[i] = replicatest.Visible(r.shard, r.catalog, playerIdentity(i), replica.AllEntities())
	}

	return out
}

func (r *reference) Recovered(shard *world.World, _ uint64, _ world.TickNum) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.shard, r.last = shard, shard.TickNum()
	r.samples = map[world.TickNum][]replicatest.State{}
	r.recovered, r.recoveredAt = r.visible(), shard.TickNum()

	return nil
}

func (r *reference) Admit(dst []world.Input) []world.Input { return dst }

func (r *reference) Committed(res *world.TickResult, _ []world.Reply) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.last = res.Tick

	if r.sampleEvery > 0 && res.Tick%r.sampleEvery == 0 {
		r.samples[res.Tick] = r.visible()
	}
}

func (r *reference) Durable(world.TickNum) {}

func (r *reference) Close(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.final = r.visible()

	return nil
}

func (r *reference) tick() world.TickNum {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.last
}

// behaviour is how a player of the integration test treats its session.
type behaviour int

const (
	// steady keeps one session.
	steady behaviour = iota
	// reconnecting drops its session from time to time and opens another.
	reconnecting
	// superseding opens a second session while the first is open, as a second device would.
	superseding
	// slow stops reading until the shard ends its session as lagged.
	slow
)

// inFlight is how far a player lets its sequence numbers run ahead of its oldest unanswered
// command: half of what the shard allows (see room).
const inFlight = session.DefaultDedupeWindow / 2

// played is what one player's run through the test came to.
type played struct {
	final                          *stream
	reconnects, supersedes, lagged int
	// unexpected counts the sessions the shard ended that the player did not mean to lose.
	unexpected int
	sessions   int
}

// play plays one player until its session has seen tick until: it hits its hero every couple of
// milliseconds and treats its session as how says. It returns with one open session and every
// command answered.
func (p *player) play(r *running, how behaviour, until world.TickNum) played {
	var out played

	l, err := p.open(nil)
	require.NoError(p.t, err)

	out.sessions++

	// A session lives for as many frames as its client has read, not for as many ticks as the
	// shard has run. A client that is behind, on a busy machine, would otherwise leave each of
	// its sessions before it had read the replies it came back for. The first session's life
	// differs by player, so that they do not all leave at once.
	const every = 150

	life := every/2 + p.index*7

	for {
		if !l.open() {
			// A session the shard ended: a host under load may find any client lagging.
			out.unexpected++
			l = p.reopen(l)
			out.sessions++

			continue
		}

		tick := l.tick()
		if tick >= until {
			break
		}

		if p.room() {
			p.hit(l)
		}

		if l.applied() >= life {
			life = every

			switch how {
			case steady:
			case reconnecting:
				l.close()
				l = p.reopen(l)
				out.reconnects++
				out.sessions++
			case superseding:
				var replaced bool

				if l, replaced = p.supersede(l); replaced {
					out.supersedes++
				} else {
					out.unexpected++
				}

				out.sessions++
			case slow:
				// Only while the others still play: it is their hits that fill the frames a
				// stalled session falls behind on. A shard nothing happens in sends frames of a
				// few bytes, which a client can leave unread for a long time.
				if tick < until/2 {
					l = p.stall(r, l)
					out.lagged++
					out.sessions++
				}
			}
		}

		time.Sleep(2 * time.Millisecond)
	}

	// Settle: every command answered, on a session that is open and receiving frames.
	deadline := time.Now().Add(60 * time.Second)

	for p.unanswered() > 0 || !l.live() {
		if !l.open() {
			out.unexpected++
			l = p.reopen(l)
		}

		require.False(p.t, time.Now().After(deadline),
			"player %d: commands %v of %d were never answered; its session is at tick %d; the shard counted %+v",
			p.index, p.waiting(), p.sent(), l.tick(), r.host.SessionStats())
		time.Sleep(5 * time.Millisecond)
	}

	out.final = l

	return out
}

// reopen opens a session after old has ended, on old's mirror, as a client that reconnects does,
// and sends the unanswered commands again.
func (p *player) reopen(old *stream) *stream {
	<-old.done

	old.mu.Lock()
	mirror := old.mirror
	old.mu.Unlock()

	var (
		l   *stream
		err error
	)

	require.Eventually(p.t, func() bool {
		l, err = p.open(mirror)

		return err == nil
	}, 30*time.Second, 10*time.Millisecond, "player %d could not reconnect: %v", p.index, err)

	p.resend(l)

	return l
}

// supersede opens a second session for the player while old is open. The shard ends old, and
// replaced reports that it ended it for that.
func (p *player) supersede(old *stream) (*stream, bool) {
	l, err := p.open(nil)
	require.NoError(p.t, err)

	replaced := false

	// Only once the old stream is over does the player know which replies it got. It was replaced,
	// unless the shard had found it lagging first, as a host under load may find any client: then
	// that is what it was told. A stream that was reset, and told nothing, fails the test.
	if err := old.ended(); connect.CodeOf(err) == connect.CodeUnavailable {
		require.ErrorContains(p.t, err, "lagged")
	} else {
		requireCode(p.t, connect.CodeAborted, err)

		replaced = true
	}

	p.resend(l)

	return l, replaced
}

// stall stops reading old until the shard has ended it as lagged, and reconnects.
func (p *player) stall(r *running, old *stream) *stream {
	deadline := time.Now().Add(60 * time.Second)

	for {
		before := r.host.SessionStats().Lagged

		old.hold.Lock()

		for r.host.SessionStats().Lagged == before {
			if time.Now().After(deadline) {
				old.hold.Unlock()
				require.FailNow(p.t, "the slow player's session was never ended as lagged")
			}

			// The shard keeps ticking, and the other players' hits keep filling the frames this
			// one does not read.
			time.Sleep(2 * time.Millisecond)
		}

		// The count may be another session's: a shard under load may find any client lagging. A
		// session the shard has ended holds no frame of a tick that ran after it did, so one
		// that goes on to show a later tick is alive, and stalls again. The margin is for the
		// tick that was running when the count moved.
		const margin = 10

		mark := r.now() + margin

		old.hold.Unlock()

		for old.open() && old.tick() <= mark {
			require.False(p.t, time.Now().After(deadline), "the slow player's stream neither ended nor went on")
			time.Sleep(time.Millisecond)
		}

		if !old.open() {
			break
		}
	}

	require.Error(p.t, old.ended())

	return p.reopen(old)
}

// TestSixteenClients is the shard as a server, end to end: a real host on a loopback port with
// the combat example and a file journal, and sixteen clients that each mirror the shard over the
// real transport for two thousand ticks, while some reconnect, some are replaced by a second
// session of their own identity, and one stops reading until it is dropped as lagged.
//
// Every mirror must hold exactly what its identity is entitled to see, at the end and at every
// sampled tick on the way. Every command must be answered exactly once. Nothing may be left
// running after the shutdown.
func TestSixteenClients(t *testing.T) {
	const (
		clients     = 16
		ticks       = 2000
		sampleEvery = 25
	)

	base := runtime.NumGoroutine()

	mods := game(clients, session.Module())
	ref := &reference{players: clients, sampleEvery: sampleEvery}

	dir := t.TempDir()

	opts := options(t, dir, mods)
	opts.Links = []server.Link{ref}
	// Every snapshot is kept, so that the whole run can be replayed from its first tick.
	opts.SnapshotEvery = 400
	opts.KeepSnapshots = -1
	// The teardown grace is left at its default. A shorter one would end the stalled session
	// sooner, but on a busy machine it also resets sessions whose last write is only slow, and a
	// stream that was reset does not say why it ended.
	opts.Sessions.LagLimit = time.Second
	opts.Sessions.CommandRate, opts.Sessions.CommandBurst = 5000, 5000

	r := boot(t, opts, mods)
	ref.catalog = r.host.Catalog()
	r.now = ref.tick
	r.start()

	players := make([]*player, clients)
	results := make([]played, clients)

	var wg sync.WaitGroup

	for i := range players {
		p := newPlayer(t, i, r.url, r.host.Catalog())
		p.sampleEvery = sampleEvery
		players[i] = p

		how := behaviour(i % 3) // steady, reconnecting, superseding
		if i == clients-1 {
			how = slow
			p.window = 64 << 10
		}

		wg.Go(func() { results[i] = p.play(r, how, ticks) })
	}

	wg.Wait()

	if t.Failed() {
		return
	}

	stats := r.host.SessionStats()

	require.NoError(t, r.stop())

	last := ref.tick()
	require.GreaterOrEqual(t, last, world.TickNum(ticks))

	var reconnects, supersedes, lagged, unexpected, commands, compared int

	for i, p := range players {
		res := &results[i]
		reconnects += res.reconnects
		supersedes += res.supersedes
		lagged += res.lagged
		unexpected += res.unexpected

		// The shutdown gave the session every frame of every tick, and then the end.
		err := res.final.ended()
		requireCode(t, connect.CodeUnavailable, err)
		require.ErrorContains(t, err, "shutting down")
		require.Equal(t, last, res.final.tick(), "player %d did not get the last tick", i)

		// The end: the mirror holds what the player is entitled to see, and nothing else.
		diff := replicatest.Diff(p.catalog, ref.final[i], res.final.held())
		require.Empty(t, diff, "player %d at the end (tick %d)", i, last)

		// On the way: the same at every sampled tick any of its sessions was at.
		p.mu.Lock()

		for tick, held := range p.samples {
			want, ok := ref.samples[tick]
			require.True(t, ok, "player %d has a sample of tick %d the reference does not", i, tick)

			for _, state := range held {
				require.Empty(t, replicatest.Diff(p.catalog, want[i], state), "player %d at tick %d", i, tick)

				compared++
			}
		}

		// Every command was answered, once.
		require.Empty(t, p.pending, "player %d has unanswered commands", i)

		for seq := uint64(1); seq <= p.seq; seq++ {
			require.Equal(t, 1, p.replies[seq], "player %d: command %d", i, seq)
		}

		require.Len(t, p.replies, int(p.seq), "player %d got replies to commands it never sent", i)
		assert.Positive(t, p.codes[worldv2.ReplyCode_REPLY_CODE_OK], "player %d: %v", i, p.codes)

		commands += int(p.seq)
		p.mu.Unlock()
	}

	t.Logf("%d ticks, %d commands, %d samples compared; %d reconnects, %d supersedes, %d lagged, %d unexpected ends",
		last, commands, compared, reconnects, supersedes, lagged, unexpected)
	t.Logf("sessions: %+v", stats)

	assert.Greater(t, compared, clients*ticks/sampleEvery/2, "too few samples were compared")
	assert.Positive(t, reconnects)
	assert.Positive(t, supersedes)
	assert.Positive(t, lagged)
	assert.GreaterOrEqual(t, stats.Superseded, uint64(supersedes))
	assert.GreaterOrEqual(t, stats.Lagged, uint64(lagged))
	assert.Equal(t, uint64(commands), stats.Admitted, "every command ran once")

	for _, p := range players {
		p.closeIdle()
	}

	requireNoGoroutineLeak(t, base)

	// The journal the run left replays, tick for tick, to the digests it recorded: the reconnects,
	// the supersedes and the session signals are all in it as inputs.
	replayed := runMain(opts, mods, "replay", "--journal", dir)
	require.Equal(t, server.ExitOK, replayed.code, "stdout: %s\nstderr: %s", replayed.stdout, replayed.stderr)

	m := replayOK.FindStringSubmatch(replayed.stdout)
	require.NotNil(t, m, "stdout: %q", replayed.stdout)
	assert.Equal(t, uint64(1), number(t, m[1]))
	assert.Equal(t, uint64(last), number(t, m[2]))
	assert.Equal(t, uint64(last), number(t, m[3]))
	t.Log(strings.TrimSpace(replayed.stdout))
}

// TeamNote is a row an entity owned by a group has.
type TeamNote struct{ N int64 }

// SeedTeamNote spawns one entity, owned by the group red, with a TeamNote.
type SeedTeamNote struct {
	Entities world.Entities
	Notes    world.Write[TeamNote]
}

// Run implements the system.
func (s SeedTeamNote) Run(world.Tick) {
	s.Notes.Set(s.Entities.Spawn(world.GroupIdentity("red")), TeamNote{N: 1})
}

// redTeam puts player 0 in the group red, and nobody else in any group.
type redTeam struct{}

func (redTeam) Groups(viewer world.Identity) []world.Identity {
	if viewer == playerIdentity(0) {
		return []world.Identity{world.GroupIdentity("red")}
	}

	return nil
}

// A player in a group receives the rows the group owns; a player outside it does not.
func TestMembershipReachesTheSessions(t *testing.T) {
	t.Parallel()

	mods := game(2, world.Module("team", world.Component[TeamNote](world.Owner), world.Init(SeedTeamNote{})))
	opts := options(t, t.TempDir(), mods)
	opts.Membership = func(*world.World) replica.Membership { return redTeam{} }

	r := serve(t, opts, mods)
	catalog := r.host.Catalog()
	entry, ok := catalog.ByName("team.TeamNote")
	require.True(t, ok)

	notes := func(index int) int {
		p := newPlayer(t, index, r.url, catalog)
		l, err := p.open(nil)
		require.NoError(t, err)
		t.Cleanup(p.closeIdle)
		require.Eventually(t, l.live, 30*time.Second, time.Millisecond)

		n := 0

		for key := range l.held().Rows {
			if key.Type == entry.ID {
				n++
			}
		}

		return n
	}

	assert.Equal(t, 1, notes(0), "player 0 hears red")
	assert.Zero(t, notes(1), "player 1 hears no group")
}
