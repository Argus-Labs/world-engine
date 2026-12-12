package fullstack_test

import (
	"bufio"
	"maps"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// envInt returns the whole number an environment variable holds, or def when it is not set.
func envInt(tb testing.TB, name string, def int) int {
	tb.Helper()

	text := os.Getenv(name)
	if text == "" {
		return def
	}

	n, err := strconv.Atoi(text)
	require.NoError(tb, err, name)

	return n
}

// requireNoGoroutineLeak waits for the goroutine count to come back to at most base.
func requireNoGoroutineLeak(tb testing.TB, base int) {
	tb.Helper()

	deadline := time.Now().Add(20 * time.Second)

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

// wireCode returns the reply code a client is sent for an outcome in the shard.
func wireCode(code cardinal.ReplyCode) cardinalv2.ReplyCode {
	switch code {
	case cardinal.CodeOK:
		return cardinalv2.ReplyCode_REPLY_CODE_OK
	case cardinal.CodeRejected:
		return cardinalv2.ReplyCode_REPLY_CODE_REJECTED
	case cardinal.CodeInternal:
		return cardinalv2.ReplyCode_REPLY_CODE_INTERNAL
	case cardinal.CodeUnhandled:
		return cardinalv2.ReplyCode_REPLY_CODE_UNHANDLED
	case cardinal.CodeForbidden:
		return cardinalv2.ReplyCode_REPLY_CODE_FORBIDDEN
	case cardinal.CodeUnknown:
		return cardinalv2.ReplyCode_REPLY_CODE_UNKNOWN
	}

	return cardinalv2.ReplyCode_REPLY_CODE_UNSPECIFIED
}

// -------------------------------------------------------------------------------------------------
// `shard replay`
// -------------------------------------------------------------------------------------------------

var (
	replayTick = regexp.MustCompile(`^tick=(\d+) digest=([0-9a-f]{16})$`)
	// The summary of a replay that did not diverge: "ok" when it verified every tick, "unverified"
	// when it could not check some.
	replayOK = regexp.MustCompile(`^replay (ok|unverified) journal=\S+ from=(\d+) to=(\d+) ticks=(\d+) ` +
		`verified=(\d+) reconstructed=(\d+) unverified=(\d+) digest=([0-9a-f]{16})$`)
	replayDiff = regexp.MustCompile(`^replay diverged journal=\S+ from=(\d+) to=(\d+) ticks=(\d+) ` +
		`verified=\d+ reconstructed=\d+ unverified=\d+ first_divergence=(\d+)$`)
)

// replayOutput is what `shard replay --digests` printed.
type replayOutput struct {
	// ok is set when the replay did not diverge, and verified when it also checked every tick.
	ok, verified    bool
	from, to, ticks uint64
	// counts are the ticks the replay verified, reconstructed and could not verify, in that order.
	counts [3]uint64
	// diverged is the first tick whose digest was not the journal's, when the replay was not ok.
	diverged uint64
	digests  map[cardinal.TickNum]uint64
}

func parseReplay(tb testing.TB, stdout string) replayOutput {
	tb.Helper()

	out := replayOutput{digests: map[cardinal.TickNum]uint64{}}
	number := func(text string, base int) uint64 {
		n, err := strconv.ParseUint(text, base, 64)
		require.NoError(tb, err)

		return n
	}

	lines := bufio.NewScanner(strings.NewReader(stdout))
	for lines.Scan() {
		line := lines.Text()

		if m := replayTick.FindStringSubmatch(line); m != nil {
			out.digests[cardinal.TickNum(number(m[1], 10))] = number(m[2], 16)

			continue
		}

		if m := replayOK.FindStringSubmatch(line); m != nil {
			out.ok, out.verified = true, m[1] == "ok"
			out.from, out.to, out.ticks = number(m[2], 10), number(m[3], 10), number(m[4], 10)
			out.counts = [3]uint64{number(m[5], 10), number(m[6], 10), number(m[7], 10)}

			continue
		}

		if m := replayDiff.FindStringSubmatch(line); m != nil {
			out.from, out.to, out.ticks = number(m[1], 10), number(m[2], 10), number(m[3], 10)
			out.diverged = number(m[4], 10)
		}
	}

	return out
}

// requireSameReplay runs `shard replay --journal dir --digests` with a build of the binary that
// wrote the journal and requires what it prints to be the replay of this process: the whole
// journal, from its first tick, every tick verified, with the same digest after every tick.
//
// The digests are compared, and not only the exit status: the exit status says the binary's
// replay agrees with the journal, and the comparison says it agrees with this process's too.
func requireSameReplay(t *testing.T, b build, s setup, dir string, want *replayed) string {
	t.Helper()

	got := runShard(t, b, s.env(dir), "replay", "--journal", dir, "--digests")
	require.Equal(t, host.ExitOK, got.code, "stdout: %.2000s\nstderr: %s", got.stdout, got.stderr)

	out := parseReplay(t, got.stdout)
	require.True(t, out.verified, "stdout: %.2000s", got.stdout)
	require.Equal(t, uint64(1), out.from)
	require.Equal(t, uint64(want.last), out.to)
	require.Equal(t, uint64(want.last), out.ticks)
	require.Equal(t, [3]uint64{uint64(want.last), 0, 0}, out.counts, "verified, reconstructed, unverified")
	require.Equal(t, want.digests, out.digests, "the binary's replay and this process's differ")

	last := strings.TrimSpace(got.stdout)

	return last[strings.LastIndexByte(last, '\n')+1:]
}

// -------------------------------------------------------------------------------------------------
// The test
// -------------------------------------------------------------------------------------------------

// answered is what the replies the players were sent came to.
type answered struct {
	commands int
	codes    map[cardinalv2.ReplyCode]int
	kinds    map[string]int
	// batched counts the replies that came in a reply batch, and framed the replies a tick gave to
	// a durable command that came in a frame instead, which a shard that holds them never sends.
	batched, framed int
}

// requireAnswered checks that every command of the players was answered exactly once, and returns
// how many there were and how the replies were coded and carried.
func requireAnswered(t *testing.T, players []*player) answered {
	t.Helper()

	out := answered{codes: make(map[cardinalv2.ReplyCode]int), kinds: map[string]int{}}

	for i, p := range players {
		// Read under the lock, assert after: a failed assertion runs the cleanups, and the
		// player's closeIdle takes p.mu.
		p.mu.Lock()
		pending, last, framed := maps.Clone(p.pending), p.seq, p.framed
		replies, answers, sent := maps.Clone(p.replies), maps.Clone(p.answers), maps.Clone(p.sent)
		p.mu.Unlock()

		require.Empty(t, pending, "player %d has unanswered commands", i)

		for seq := uint64(1); seq <= last; seq++ {
			require.Equal(t, 1, replies[seq], "player %d: command %d", i, seq)

			out.codes[answers[seq].code]++

			if answers[seq].batched {
				out.batched++
			}
		}

		require.Len(t, replies, int(last), "player %d got replies to commands it never sent", i)

		for kind, n := range sent {
			out.kinds[kind] += n
		}

		out.commands += int(last)
		out.framed += framed
	}

	return out
}

// TestFullStack is the example as a game ships it, end to end: the shard binary in a process of
// its own, on a loopback port the system picked, with a file journal, and sixteen clients that
// each play a hero over the real transport for two thousand ticks, while some reconnect and some
// are replaced by a second session of their own identity. The arena's runs end and start again
// under them, and now and then a tick aborts.
//
// The reference is the journal the process left, replayed in this process. Every mirror must have
// held exactly what its identity may see of the replayed state, at every sampled tick and at the
// end. Every command must have exactly one reply, the one the journal says it had. Nothing may be
// left running in this process, and the binary's own replay of the journal must give the digests
// this process's replay gave.
//
// FULLSTACK_TICKS and FULLSTACK_TICK_RATE make the run longer or change its pace.
func TestFullStack(t *testing.T) {
	const (
		clients     = 16
		sampleEvery = 20
	)

	ticks := cardinal.TickNum(envInt(t, "FULLSTACK_TICKS", 2000))
	s := setup{
		tickRate: envInt(t, "FULLSTACK_TICK_RATE", 100),
		seats:    clients, mobs: 200, runTicks: 900, chaos: true, snapshotRate: 250,
	}

	// Built before the goroutines are counted: the go command is run for it.
	binary(t, native())

	_, catalog := s.build(t)
	base := runtime.NumGoroutine()
	dir := t.TempDir()

	srv, start := serve(t, s, dir)
	require.True(t, start.fresh)

	f := &field{catalog: catalog, orders: newOrders(t, catalog), chaos: s.chaos}
	f.url.Store(&start.url)
	f.until.Store(uint64(ticks))

	players := make([]*player, clients)
	results := make([]played, clients)

	var wg sync.WaitGroup

	for i := range players {
		p := newPlayer(t, f, i)
		p.sampleEvery = sampleEvery
		players[i] = p

		t.Cleanup(p.closeIdle)

		wg.Go(func() { results[i] = p.play(behaviour(i % 3)) })
	}

	wg.Wait()

	if t.Failed() {
		return
	}

	// The shard is told to stop: every session gets every frame of every tick, and then the end.
	srv.stop()

	var reconnects, supersedes, unexpected, sessions int

	for i := range players {
		res := &results[i]
		reconnects += res.reconnects
		supersedes += res.supersedes
		unexpected += res.unexpected
		sessions += res.sessions

		err := res.final.ended()
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "player %d: %v", i, err)
		require.ErrorContains(t, err, "shutting down")
	}

	last := results[0].final.tick()
	require.GreaterOrEqual(t, last, ticks)

	for i := range players {
		require.Equal(t, last, results[i].final.tick(), "player %d did not get the last tick", i)
	}

	got := requireAnswered(t, players)
	commands, codes, kinds := got.commands, got.codes, got.kinds

	for _, p := range players {
		p.closeIdle()
	}

	requireNoGoroutineLeak(t, base)

	// The reference: the journal, replayed here.
	check, lost := newChecker(t, catalog, players, nil, last)
	require.Zero(t, lost)

	replay := replayJournal(t, s, dir, check.visit)
	require.Equal(t, last, replay.last, "the journal ends at the tick the sessions ended at")
	require.Empty(t, check.samples, "the players have samples of ticks the journal does not")

	for i := range players {
		check.requireEnd(i, last, results[i].final.held())
	}

	// Every command ran once, in the tick the journal says, with the outcome the client was sent.
	// A reply a client missed is sent again, from memory, on the session it repeated the command
	// on, which is at a later tick.
	onTime := 0

	for i, p := range players {
		for seq := uint64(1); seq <= p.seq; seq++ {
			ran := replay.ran[issued{sender: playerIdentity(i), seq: seq}]
			require.Len(t, ran, 1, "player %d: command %d ran %d times", i, seq, len(ran))

			got := p.answers[seq]
			require.Equal(t, wireCode(ran[0].code), got.code, "player %d: command %d", i, seq)
			require.GreaterOrEqual(t, got.at.tick, ran[0].tick, "player %d: command %d", i, seq)

			if got.at.tick == ran[0].tick {
				onTime++
			}
		}
	}

	require.Equal(t, commands, replay.commands(), "the journal ran other commands than the players sent")

	t.Logf("%d ticks at %d Hz, %d commands, %d replies (%d of the tick that ran their command, %d sent again later; "+
		"%d in reply batches), %d samples compared; %d sessions: %d reconnects, %d supersedes, %d unexpected ends; "+
		"%d ticks aborted",
		last, s.tickRate, commands, commands, onTime, commands-onTime, got.batched, check.compared,
		sessions, reconnects, supersedes, unexpected, srv.out.aborted())
	t.Logf("commands sent %v; replies %v", kinds, codes)

	// The replies to Cast, which the game declares durable, came in reply batches, and none of what a
	// tick answered one with came in a frame.
	assert.Positive(t, got.batched, "no reply came in a reply batch")
	assert.Zero(t, got.framed, "replies to durable commands came in frames")

	assert.Greater(t, check.compared, clients*int(ticks)/sampleEvery/2, "too few samples were compared")
	assert.Positive(t, reconnects)
	assert.Positive(t, supersedes)
	assert.Positive(t, codes[cardinalv2.ReplyCode_REPLY_CODE_OK])
	assert.Positive(t, codes[cardinalv2.ReplyCode_REPLY_CODE_REJECTED])
	assert.Positive(t, srv.out.aborted(), "no tick aborted")
	assert.Positive(t, codes[cardinalv2.ReplyCode_REPLY_CODE_INTERNAL], "no command was in a tick that aborted")

	for _, kind := range []string{"move", "cast", "swing", "attack", "inflict", "trip"} {
		assert.Positive(t, kinds[kind], "no %s command was sent", kind)
	}

	// The binary's own replay of what it wrote.
	t.Log(requireSameReplay(t, native(), s, dir, replay))
}
