package server_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/journal"
	"github.com/argus-labs/world-engine/pkg/world/server"
)

// -------------------------------------------------------------------------------------------------
// The Link seam
// -------------------------------------------------------------------------------------------------

type linkCall struct {
	kind string
	tick world.TickNum
}

// recordingLink is a Link that writes down every call it gets and admits a fixed number of inputs
// per tick.
type recordingLink struct {
	// admits is how many inputs the link puts in every tick.
	admits int
	// failRecovery, when set, is what Recovered returns.
	failRecovery error
	// onCommitted, when set, is called from Committed, on the tick loop's goroutine.
	onCommitted func(shard *world.World, res *world.TickResult)
	// onClose, when set, is called from Close.
	onClose func(shard *world.World)

	// busy counts the calls in progress: the host never makes two at once.
	busy       atomic.Int32
	concurrent atomic.Bool

	mu      sync.Mutex
	calls   []linkCall
	shard   *world.World
	history uint64
	durable world.TickNum
	// replies counts the replies handed to Committed, and wrong the ticks that brought another
	// number of them than the link admitted.
	replies int
	wrong   int
	codes   map[world.ReplyCode]int
	seq     uint32
}

var _ server.Link = (*recordingLink)(nil)

func (l *recordingLink) enter(kind string, tick world.TickNum) func() {
	if l.busy.Add(1) != 1 {
		l.concurrent.Store(true)
	}

	l.mu.Lock()
	l.calls = append(l.calls, linkCall{kind: kind, tick: tick})
	l.mu.Unlock()

	return func() { l.busy.Add(-1) }
}

func (l *recordingLink) Recovered(shard *world.World, history uint64, durable world.TickNum) error {
	defer l.enter("recovered", shard.TickNum())()

	l.mu.Lock()
	l.shard, l.history, l.durable = shard, history, durable
	l.mu.Unlock()

	return l.failRecovery
}

func (l *recordingLink) Admit(dst []world.Input) []world.Input {
	defer l.enter("admit", 0)()

	for range l.admits {
		// What a real link sends most: an acknowledgement, which any shard accepts.
		l.seq++
		dst = append(dst, world.Input{
			Sender: world.HostIdentity,
			Body:   world.OutboxAck{ID: world.OutboxID{Tick: 1, Seq: l.seq}},
		})
	}

	return dst
}

func (l *recordingLink) Committed(res *world.TickResult, replies []world.Reply) {
	defer l.enter("committed", res.Tick)()

	l.mu.Lock()
	l.replies += len(replies)

	if len(replies) != l.admits {
		l.wrong++
	}

	if l.codes == nil {
		l.codes = make(map[world.ReplyCode]int)
	}

	for i := range replies {
		l.codes[replies[i].Code]++
	}

	shard := l.shard
	l.mu.Unlock()

	if l.onCommitted != nil {
		l.onCommitted(shard, res)
	}
}

func (l *recordingLink) Durable(through world.TickNum) {
	defer l.enter("durable", through)()
}

func (l *recordingLink) Close(context.Context) error {
	defer l.enter("close", 0)()

	if l.onClose != nil {
		l.mu.Lock()
		shard := l.shard
		l.mu.Unlock()

		l.onClose(shard)
	}

	return nil
}

func (l *recordingLink) snapshot() []linkCall {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]linkCall(nil), l.calls...)
}

// committed returns the last tick the link was told committed.
func (l *recordingLink) committed() world.TickNum {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, v := range slices.Backward(l.calls) {
		if v.kind == "committed" {
			return v.tick
		}
	}

	return 0
}

// toldDurable returns the last watermark the link was told was durable.
func (l *recordingLink) toldDurable() world.TickNum {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, v := range slices.Backward(l.calls) {
		if v.kind == "durable" {
			return v.tick
		}
	}

	return 0
}

// TestLinkCalls: a link is recovered once before anything else, then asked for inputs and told
// the result around every tick, told of durability as it moves and at the end for everything,
// and closed once, last. Its own inputs' replies come back to it, and to no other link.
func TestLinkCalls(t *testing.T) {
	t.Parallel()

	mods := game(2)
	first, second := &recordingLink{admits: 2}, &recordingLink{admits: 0}

	opts := options(t, t.TempDir(), mods)
	opts.Links = []server.Link{first, second}

	r := serve(t, opts, mods)

	require.Eventually(t, func() bool { return first.committed() >= 60 }, 30*time.Second, time.Millisecond)
	require.NoError(t, r.stop())

	for name, link := range map[string]*recordingLink{"first": first, "second": second} {
		calls := link.snapshot()
		require.NotEmpty(t, calls, name)

		assert.False(t, link.concurrent.Load(), "%s: two calls ran at once", name)
		assert.Equal(t, "recovered", calls[0].kind, name)
		assert.Equal(t, "close", calls[len(calls)-1].kind, name)
		assert.Equal(t, r.host.History(), link.history, name)
		assert.Zero(t, link.durable, "%s: a new journal has nothing durable but its genesis", name)

		var (
			lastTick, lastDurable world.TickNum
			admitted              bool
			counts                = map[string]int{}
		)

		for i, call := range calls {
			counts[call.kind]++

			switch call.kind {
			case "admit":
				require.False(t, admitted, "%s: call %d: two Admits with no tick between", name, i)

				admitted = true
			case "committed":
				require.True(t, admitted, "%s: call %d: Committed with no Admit before it", name, i)
				require.Equal(t, lastTick+1, call.tick, "%s: call %d: ticks out of order", name, i)

				admitted, lastTick = false, call.tick
			case "durable":
				require.Greater(t, call.tick, lastDurable, "%s: call %d: durability went back", name, i)
				require.LessOrEqual(t, call.tick, lastTick, "%s: call %d: durable beyond what ran", name, i)

				lastDurable = call.tick
			}
		}

		assert.Equal(t, 1, counts["recovered"], name)
		assert.Equal(t, 1, counts["close"], name)
		assert.False(t, admitted, "%s: an Admit was never followed by its tick", name)
		assert.GreaterOrEqual(t, lastTick, world.TickNum(60), name)
		assert.Equal(t, lastTick, lastDurable, "%s: the last Durable must cover the last tick", name)
		assert.Zero(t, link.wrong, "%s: a tick brought the wrong number of replies", name)
		assert.Equal(t, link.admits*int(lastTick), link.replies, name)
	}

	assert.Equal(t, first.replies, first.codes[world.CodeOK], "an acknowledgement is accepted: %v", first.codes)
}

// TestLinkThatCannotRecoverStopsTheShard: the shard does not tick when a link fails to recover,
// and the links that did recover are closed.
func TestLinkThatCannotRecoverStopsTheShard(t *testing.T) {
	t.Parallel()

	mods := game(1)
	boom := errors.New("no peers")
	first, second, third := &recordingLink{}, &recordingLink{failRecovery: boom}, &recordingLink{}

	opts := options(t, t.TempDir(), mods)
	opts.Links = []server.Link{first, second, third}

	h, err := server.New(opts, mods...)
	require.NoError(t, err)

	err = h.Serve(t.Context())
	require.ErrorIs(t, err, boom)

	kinds := func(l *recordingLink) []string {
		var out []string
		for _, call := range l.snapshot() {
			out = append(out, call.kind)
		}

		return out
	}

	assert.Equal(t, []string{"recovered", "close"}, kinds(first))
	assert.Equal(t, []string{"recovered"}, kinds(second))
	assert.Empty(t, kinds(third))
}

// -------------------------------------------------------------------------------------------------
// The journal directory
// -------------------------------------------------------------------------------------------------

// start boots a host on dir, ticks it a little, stops it, and returns it.
func start(t *testing.T, dir string, edit func(*server.Options)) *server.Server {
	t.Helper()

	mods := game(2)
	link := &recordingLink{}

	opts := options(t, dir, mods)
	opts.Links = []server.Link{link}

	if edit != nil {
		edit(&opts)
	}

	r := serve(t, opts, mods)

	require.Eventually(t, func() bool { return link.committed() >= 20 }, 30*time.Second, time.Millisecond)
	require.NoError(t, r.stop())

	return r.host
}

// TestHistoryIsTheJournals: a journal keeps its history across starts, and a journal started
// again from nothing is another history.
func TestHistoryIsTheJournals(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	first := start(t, dir, nil)
	second := start(t, dir, nil)

	require.NotZero(t, first.History())
	assert.Equal(t, first.History(), second.History(), "two starts on one journal are one history")
	assert.False(t, second.Recovery().Fresh)
	assert.GreaterOrEqual(t, uint64(second.Recovery().Tick), uint64(20))

	// The journal is wiped, and host.json with it.
	require.NoError(t, os.RemoveAll(dir))

	third := start(t, dir, nil)
	assert.True(t, third.Recovery().Fresh)
	assert.NotEqual(t, first.History(), third.History(), "a wiped journal is another history")

	// The journal is wiped and host.json is left behind: still another history.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	for _, entry := range entries {
		if entry.Name() != "host.json" {
			require.NoError(t, os.Remove(filepath.Join(dir, entry.Name())))
		}
	}

	fourth := start(t, dir, nil)
	assert.True(t, fourth.Recovery().Fresh)
	assert.NotEqual(t, third.History(), fourth.History(), "a wiped journal is another history")
}

// TestJournalWithoutItsHistoryIsRefused: a journal that has a log and no host.json does not
// start. A history invented for it would be one its peers never heard of.
func TestJournalWithoutItsHistoryIsRefused(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	start(t, dir, nil)

	require.NoError(t, os.Remove(filepath.Join(dir, "host.json")))

	mods := game(2)
	_, err := server.New(options(t, dir, mods), mods...)
	require.ErrorContains(t, err, "host.json")
	require.ErrorContains(t, err, "has a log")

	// Nothing was written for it: the refusal is the same the next time.
	_, err = server.New(options(t, dir, mods), mods...)
	require.ErrorContains(t, err, "host.json")
}

// TestStreamEpochGrowsWithEveryStart: every start is a new stream epoch, above the last, across a
// wipe of the journal too as long as host.json is there to remember.
func TestStreamEpochGrowsWithEveryStart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	first := start(t, dir, nil).StreamEpoch()
	second := start(t, dir, nil).StreamEpoch()
	third := start(t, dir, nil).StreamEpoch()

	assert.NotZero(t, first)
	assert.Greater(t, second, first)
	assert.Greater(t, third, second)
}

// TestGenesisIsTheJournals: the genesis chosen at a journal's first start is kept, a configured
// one is used, and a journal is not started under another genesis than its own.
func TestGenesisIsTheJournals(t *testing.T) {
	t.Parallel()

	genesis := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	dir := t.TempDir()

	start(t, dir, func(o *server.Options) { o.Genesis = genesis })
	// The same genesis again, and none at all: both are the journal's own.
	start(t, dir, func(o *server.Options) { o.Genesis = genesis })
	start(t, dir, nil)

	mods := game(2)
	opts := options(t, dir, mods)
	opts.Genesis = genesis.Add(time.Hour)

	_, err := server.New(opts, mods...)
	require.ErrorContains(t, err, "one genesis")

	// With no genesis configured, the first start chooses one and the second keeps it: the
	// journal would refuse a shard built with another.
	chosen := t.TempDir()
	start(t, chosen, nil)
	start(t, chosen, nil)
}

// TestOneHostPerJournalDirectory: a second host on a directory in use does not start, and leaves
// the first one's journal alone.
func TestOneHostPerJournalDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mods := game(2)

	first, err := server.New(options(t, dir, mods), mods...)
	require.NoError(t, err)

	_, err = server.New(options(t, dir, mods), mods...)
	require.ErrorIs(t, err, server.ErrJournalInUse)
	require.ErrorIs(t, err, journal.ErrLocked)
	require.ErrorContains(t, err, dir)

	require.NoError(t, first.Close())

	// Released: the directory can be taken again.
	second, err := server.New(options(t, dir, mods), mods...)
	require.NoError(t, err)
	require.NoError(t, second.Close())
}

// TestBootRefusesAStaleLock: a build whose types do not match the lock it was given does not
// start.
func TestBootRefusesAStaleLock(t *testing.T) {
	t.Parallel()

	mods := game(2)
	opts := options(t, t.TempDir(), mods)
	// The lock of a game without the debug module, for a game with it.
	withDebug := append(mods, server.DebugModule()) //nolint:gocritic // a new slice on purpose

	_, err := server.New(opts, withDebug...)
	require.ErrorContains(t, err, "does not match its wire lock")
}
