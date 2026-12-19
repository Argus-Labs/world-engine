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

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/wire"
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
	// onFlush, when set, is called from Flush.
	onFlush func()
	// onClose, when set, is called from Close.
	onClose func(shard *world.World)

	// busy counts the calls in progress: the host never makes two at once.
	busy       atomic.Int32
	concurrent atomic.Bool

	mu       sync.Mutex
	calls    []linkCall
	shard    *world.World
	history  uint64
	durable  world.TickNum
	poisoned []string
	// replies counts the replies handed to Committed, and wrong the ticks that brought another
	// number of them than the link admitted.
	replies int
	wrong   int
	codes   map[world.ReplyCode]int
	seq     int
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

func (l *recordingLink) Recovered(shard *world.World, history uint64, durable world.TickNum, poisoned []string) error {
	defer l.enter("recovered", shard.TickNum())()

	l.mu.Lock()
	l.shard, l.history, l.durable = shard, history, durable
	l.poisoned = slices.Clone(poisoned)
	l.mu.Unlock()

	return l.failRecovery
}

func (l *recordingLink) Admit(dst []world.InputItem) ([]world.InputItem, []string) {
	defer l.enter("admit", 0)()

	for range l.admits {
		l.seq++
		dst = append(dst, world.InputItem{
			Sender: world.HostIdentity,
			Body:   Pulse{Value: l.seq},
		})
	}

	return dst, nil
}

func (l *recordingLink) Committed(res *world.TickResult, replies []world.Reply) []world.OutboxID {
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

	return nil
}

func (l *recordingLink) Durable(through world.TickNum) {
	defer l.enter("durable", through)()
}

func (l *recordingLink) Flush(context.Context) error {
	defer l.enter("flush", 0)()

	if l.onFlush != nil {
		l.onFlush()
	}

	return nil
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
// flushed once before close, and closed once, last. Its own inputs' replies come back to it, and
// to no other link.
func TestLinkCalls(t *testing.T) {
	t.Parallel()

	factory := game(2)
	first, second := &recordingLink{admits: 2}, &recordingLink{admits: 0}

	opts := options(t, t.TempDir(), factory)
	opts.SnapshotRate = 20
	opts.Links = []server.Link{first, second}

	r := serve(t, opts, factory)

	require.Eventually(t, func() bool { return first.committed() >= 60 }, 30*time.Second, time.Millisecond)
	require.NoError(t, r.stop())

	for name, link := range map[string]*recordingLink{"first": first, "second": second} {
		calls := link.snapshot()
		require.NotEmpty(t, calls, name)

		assert.False(t, link.concurrent.Load(), "%s: two calls ran at once", name)
		assert.Equal(t, "recovered", calls[0].kind, name)
		assert.Equal(t, "flush", calls[len(calls)-2].kind, name)
		assert.Equal(t, "close", calls[len(calls)-1].kind, name)
		assert.Equal(t, r.host.History(), link.history, name)
		assert.Zero(t, link.durable, "%s: a fresh snapshot directory has nothing durable yet", name)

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
		assert.Equal(t, 1, counts["flush"], name)
		assert.Equal(t, 1, counts["close"], name)
		assert.False(t, admitted, "%s: an Admit was never followed by its tick", name)
		assert.GreaterOrEqual(t, lastTick, world.TickNum(60), name)
		assert.Equal(t, lastTick, lastDurable, "%s: the last Durable must cover the last tick", name)
		assert.Zero(t, link.wrong, "%s: a tick brought the wrong number of replies", name)
		assert.Equal(t, link.admits*int(lastTick), link.replies, name)
	}

	assert.Equal(t, first.replies, first.codes[world.CodeOK], "an input is accepted: %v", first.codes)
}

// TestLinkThatCannotRecoverStopsTheShard: the shard does not tick when a link fails to recover,
// and the links that did recover are closed (without Flush).
func TestLinkThatCannotRecoverStopsTheShard(t *testing.T) {
	t.Parallel()

	factory := game(1)
	boom := errors.New("no peers")
	first, second, third := &recordingLink{}, &recordingLink{failRecovery: boom}, &recordingLink{}

	opts := options(t, t.TempDir(), factory)
	opts.Links = []server.Link{first, second, third}

	h, err := server.New(opts, factory)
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
// The snapshot directory
// -------------------------------------------------------------------------------------------------

// start boots a host on dir, ticks it a little, stops it, and returns it.
func start(t *testing.T, dir string, edit func(*server.Options)) *server.Server {
	t.Helper()

	factory := game(2)
	link := &recordingLink{}

	opts := options(t, dir, factory)
	opts.Links = []server.Link{link}

	if edit != nil {
		edit(&opts)
	}

	r := serve(t, opts, factory)

	require.Eventually(t, func() bool { return link.committed() >= 20 }, 30*time.Second, time.Millisecond)
	require.NoError(t, r.stop())

	return r.host
}

// TestHistoryIsTheSnapshots: a snapshot directory keeps its history across starts, and a directory
// started again from nothing is another history.
func TestHistoryIsTheSnapshots(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	first := start(t, dir, nil)
	second := start(t, dir, nil)

	require.NotZero(t, first.History())
	assert.Equal(t, first.History(), second.History(), "two starts on one snapshot directory are one history")
	assert.False(t, second.Recovery().Fresh)
	assert.True(t, second.Recovery().SameSchema)
	assert.GreaterOrEqual(t, uint64(second.Recovery().Tick), uint64(20))

	// The directory is wiped, and host.json with it.
	require.NoError(t, os.RemoveAll(dir))

	third := start(t, dir, nil)
	assert.True(t, third.Recovery().Fresh)
	assert.NotEqual(t, first.History(), third.History(), "a wiped directory is another history")

	// The snapshots are wiped and host.json is left behind: still another history.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	for _, entry := range entries {
		if entry.Name() != "host.json" {
			require.NoError(t, os.Remove(filepath.Join(dir, entry.Name())))
		}
	}

	fourth := start(t, dir, nil)
	assert.True(t, fourth.Recovery().Fresh)
	assert.NotEqual(t, third.History(), fourth.History(), "wiped snapshots start another history")
}

// TestSnapshotDirWithoutHostJSONIsRefused: a snapshot directory that has snapshots and no
// host.json does not start. A history invented for it would be one its peers never heard of.
func TestSnapshotDirWithoutHostJSONIsRefused(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	start(t, dir, nil)

	require.NoError(t, os.Remove(filepath.Join(dir, "host.json")))

	factory := game(2)
	_, err := server.New(options(t, dir, factory), factory)
	require.ErrorContains(t, err, "host.json")
	require.ErrorContains(t, err, "has snapshots")

	// Nothing was written for it: the refusal is the same the next time.
	_, err = server.New(options(t, dir, factory), factory)
	require.ErrorContains(t, err, "host.json")
}

// TestStreamEpochGrowsWithEveryStart: every start is a new stream epoch, above the last, across a
// wipe of snapshots too as long as host.json is there to remember.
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

// TestGenesisIsTheSnapshotHistorys: the genesis chosen at a snapshot directory's first start is
// kept, a configured one is used, and a directory is not started under another genesis than its own.
func TestGenesisIsTheSnapshotHistorys(t *testing.T) {
	t.Parallel()

	genesis := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	dir := t.TempDir()

	start(t, dir, func(o *server.Options) { o.Genesis = genesis })
	// The same genesis again, and none at all: both are the history's own.
	start(t, dir, func(o *server.Options) { o.Genesis = genesis })
	start(t, dir, nil)

	factory := game(2)
	opts := options(t, dir, factory)
	opts.Genesis = genesis.Add(time.Hour)

	_, err := server.New(opts, factory)
	require.ErrorContains(t, err, "one genesis")

	// With no genesis configured, the first start chooses one and the second keeps it.
	chosen := t.TempDir()
	start(t, chosen, nil)
	start(t, chosen, nil)
}

// TestOneHostPerSnapshotDirectory: a second host on a directory in use does not start, and leaves
// the first one's snapshots alone.
func TestOneHostPerSnapshotDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	factory := game(2)

	first, err := server.New(options(t, dir, factory), factory)
	require.NoError(t, err)

	_, err = server.New(options(t, dir, factory), factory)
	require.ErrorIs(t, err, server.ErrSnapshotDirInUse)
	require.ErrorContains(t, err, dir)

	require.NoError(t, first.Close())

	// Released: the directory can be taken again.
	second, err := server.New(options(t, dir, factory), factory)
	require.NoError(t, err)
	require.NoError(t, second.Close())
}

// TestBootRefusesAStaleLock: a build whose types do not match the lock it was given does not
// start.
func TestBootRefusesAStaleLock(t *testing.T) {
	t.Parallel()

	base := game(2)
	opts := options(t, t.TempDir(), base)

	// The lock of a game without trouble types, for a game with them.
	expanded := game(2, withTrouble)

	_, err := server.New(opts, expanded)
	require.ErrorContains(t, err, "does not match its wire lock")
}

// TestBootRefusesMissingCodec: wire.BindText is strict (no reflection fallback); omitting a
// generated codec fails boot with wire.ErrMissingCodec.
func TestBootRefusesMissingCodec(t *testing.T) {
	t.Parallel()

	factory := game(2)
	opts := options(t, t.TempDir(), factory)
	opts.Codecs = opts.Codecs[1:]

	_, err := server.New(opts, factory)
	require.ErrorIs(t, err, wire.ErrMissingCodec)
}

// TestBootBindsSnapshotters: custom world.Snapshotter sections require no wire codec, bind strictly
// via wire.WithSnapshotters, and persist across restarts with OnRestore hooks.
func TestBootBindsSnapshotters(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	var restored atomic.Int32

	factory := game(1, withSnapshotter, func(c *gameConfig) {
		c.onRestore = func(*world.RestoreContext) { restored.Add(1) }
	})

	link := &recordingLink{}
	opts := options(t, dir, factory)
	opts.Links = []server.Link{link}

	r := serve(t, opts, factory)
	require.Eventually(t, func() bool { return link.committed() >= 10 }, 30*time.Second, time.Millisecond)
	require.NoError(t, r.stop())
	assert.Zero(t, restored.Load(), "fresh boot does not run OnRestore")

	next := boot(t, options(t, dir, factory), factory)
	rec := next.host.Recovery()
	require.NoError(t, next.host.Close())

	assert.False(t, rec.Fresh)
	assert.Equal(t, int32(1), restored.Load(), "restart runs OnRestore after snapshot load")
}
