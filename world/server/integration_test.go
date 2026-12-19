package server_test

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/sync/synctest"
	"github.com/argus-labs/world-engine/world/wire"
)

// reference is a Link that reads, straight from the shard on the tick loop's goroutine, what each
// player is entitled to see: at the sampled ticks and when the shard stops.
type reference struct {
	catalog     *wire.Catalog
	players     int
	sampleEvery world.TickNum

	mu          sync.Mutex
	shard       *world.World
	samples     map[world.TickNum][]synctest.State
	recovered   []synctest.State
	recoveredAt world.TickNum
	final       []synctest.State
	last        world.TickNum
}

var _ server.Link = (*reference)(nil)

func (r *reference) visible() []synctest.State {
	out := make([]synctest.State, r.players)
	for i := range out {
		out[i] = synctest.Visible(r.shard, r.catalog, playerIdentity(i), worldsync.AllEntities())
	}

	return out
}

func (r *reference) Recovered(shard *world.World, _ uint64, _ world.TickNum, _ []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.shard, r.last = shard, shard.TickNum()
	r.samples = map[world.TickNum][]synctest.State{}
	r.recovered, r.recoveredAt = r.visible(), shard.TickNum()

	return nil
}

func (r *reference) Admit(dst []world.InputItem) ([]world.InputItem, []string) { return dst, nil }

func (r *reference) Committed(res *world.TickResult, _ []world.Reply) []world.OutboxID {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.last = res.Tick

	if r.sampleEvery > 0 && res.Tick%r.sampleEvery == 0 {
		r.samples[res.Tick] = r.visible()
	}

	return nil
}

func (r *reference) Durable(world.TickNum)       {}
func (r *reference) Flush(context.Context) error { return nil }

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

type behaviour int

const (
	steady behaviour = iota
	reconnecting
	superseding
	slow
)

const inFlight = session.DefaultDedupeWindow / 2

type played struct {
	final                          *stream
	reconnects, supersedes, lagged int
	unexpected                     int
	sessions                       int
}

func (p *player) play(r *running, how behaviour, until world.TickNum) played {
	p.t.Helper()

	var out played

	l, err := p.open(nil)
	require.NoError(p.t, err)

	out.sessions++

	const every = 150

	life := every/2 + p.index*7

	for {
		if !l.open() {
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
				if tick < until/2 {
					l = p.stall(r, l)
					out.lagged++
					out.sessions++
				}
			}
		}

		time.Sleep(2 * time.Millisecond)
	}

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

func (p *player) reopen(old *stream) *stream {
	p.t.Helper()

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

func (p *player) supersede(old *stream) (*stream, bool) {
	p.t.Helper()

	l, err := p.open(nil)
	require.NoError(p.t, err)

	replaced := false

	if err := old.ended(); connect.CodeOf(err) == connect.CodeUnavailable {
		require.ErrorContains(p.t, err, "lagged")
	} else {
		requireCode(p.t, connect.CodeAborted, err)

		replaced = true
	}

	p.resend(l)

	return l, replaced
}

func (p *player) stall(r *running, old *stream) *stream {
	p.t.Helper()

	deadline := time.Now().Add(60 * time.Second)

	for {
		before := r.host.SessionStats().Lagged

		old.hold.Lock()

		for r.host.SessionStats().Lagged == before {
			if time.Now().After(deadline) {
				old.hold.Unlock()
				require.FailNow(p.t, "the slow player's session was never ended as lagged")
			}

			time.Sleep(2 * time.Millisecond)
		}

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

// TestSixteenClients is the shard as a server, end to end: sixteen clients mirroring over the real
// transport while reconnecting, superseding, and lagging, verified against the shard at sampled
// ticks and at shutdown, followed by clean snapshot recovery.
func TestSixteenClients(t *testing.T) {
	const (
		clients     = 16
		ticks       = 2000
		sampleEvery = 25
	)

	base := runtime.NumGoroutine()

	factory := game(clients, withSignals)
	ref := &reference{players: clients, sampleEvery: sampleEvery}

	dir := t.TempDir()

	opts := options(t, dir, factory)
	opts.Links = []server.Link{ref}
	opts.SnapshotRate = 400
	opts.KeepSnapshots = 3
	opts.Sessions.LagLimit = time.Second
	opts.Sessions.CommandRate, opts.Sessions.CommandBurst = 5000, 5000

	r := boot(t, opts, factory)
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

		how := behaviour(i % 3)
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

		err := res.final.ended()
		requireCode(t, connect.CodeUnavailable, err)
		require.ErrorContains(t, err, "shutting down")
		require.Equal(t, last, res.final.tick(), "player %d did not get the last tick", i)

		diff := synctest.Diff(p.catalog, ref.final[i], res.final.held())
		require.Empty(t, diff, "player %d at the end (tick %d)", i, last)

		p.mu.Lock()

		for tick, held := range p.samples {
			want, ok := ref.samples[tick]
			require.True(t, ok, "player %d has a sample of tick %d the reference does not", i, tick)

			for _, state := range held {
				require.Empty(t, synctest.Diff(p.catalog, want[i], state), "player %d at tick %d", i, tick)

				compared++
			}
		}

		require.Empty(t, p.pending, "player %d has unanswered commands", i)

		for seq := uint64(1); seq <= p.seq; seq++ {
			require.Equal(t, 1, p.replies[seq], "player %d: command %d", i, seq)
		}

		require.Len(t, p.replies, int(p.seq), "player %d got replies to commands it never sent", i)
		assert.Positive(t, p.codes[worldv3.ReplyCode_REPLY_CODE_OK], "player %d: %v", i, p.codes)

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

	// Clean shutdown snapshot restores at exact final tick and state.
	restoredRef := &reference{catalog: ref.catalog, players: clients}
	restoredOpts := options(t, dir, factory)
	restoredOpts.Links = []server.Link{restoredRef}

	restarted := serve(t, restoredOpts, factory)
	require.Equal(t, last, restarted.host.Recovery().Snapshot)
	require.NoError(t, restarted.stop())

	for i := range clients {
		require.Empty(t, synctest.Diff(ref.catalog, ref.final[i], restoredRef.recovered[i]),
			"player %d restored state differs from shutdown state", i)
	}

	requireNoGoroutineLeak(t, base)
}
