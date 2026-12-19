package server_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/snapshot"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// crashSnapshotRate is the snapshot interval of these tests' hosts.
const crashSnapshotRate = 10

// -------------------------------------------------------------------------------------------------
// A client that keeps its sequence space
// -------------------------------------------------------------------------------------------------

// caller is one client instance: it keeps the stream epoch and reconnect token it was told, names
// them in its hello, and sends a command again under the sequence number it had.
type caller struct {
	t       *testing.T
	index   int
	catalog *wire.Catalog
	mirror  *worldsync.Mirror

	attackID, boomID uint32

	mu      sync.Mutex
	replies map[uint64][]worldsync.Reply
	token   []byte
	kept    bool
	hello   bool
	tick    world.TickNum
	ready   bool
	err     error

	sess      *session.ClientSession
	cancel    context.CancelFunc
	done      chan struct{}
	closeIdle func()
}

func newCaller(t *testing.T, index int, catalog *wire.Catalog) *caller {
	t.Helper()

	attack, ok := catalog.ByName("combat.AttackPlayerCommand")
	require.True(t, ok)

	c := &caller{t: t, index: index, catalog: catalog, mirror: worldsync.NewMirror(catalog), attackID: attack.ID}

	if boom, has := catalog.ByName("trouble.Boom"); has {
		c.boomID = boom.ID
	}

	return c
}

// connect opens a session on the host at url, with the hello the client's mirror gives, and waits
// for its baseline.
func (c *caller) connect(url string) *caller {
	c.t.Helper()

	httpClient, closeIdle := session.NewH2CClient()
	ctx, cancel := context.WithCancel(c.t.Context())

	header := http.Header{}
	header.Set(session.DevPlayerIDHeader, playerName(c.index))

	c.mu.Lock()
	hello := c.mirror.Hello()
	c.replies, c.hello, c.ready, c.err = map[uint64][]worldsync.Reply{}, false, false, nil
	c.mu.Unlock()

	sess, err := session.NewClient(httpClient, url).Open(ctx, hello, header)
	require.NoError(c.t, err)

	c.sess, c.cancel, c.closeIdle, c.done = sess, cancel, closeIdle, make(chan struct{})

	go c.read(sess, c.done)

	c.t.Cleanup(c.close)

	require.Eventually(c.t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		return c.ready || c.err != nil
	}, 30*time.Second, time.Millisecond, "player %d has no baseline", c.index)

	c.mu.Lock()
	defer c.mu.Unlock()

	require.NoError(c.t, c.err)

	return c
}

func (c *caller) read(sess *session.ClientSession, done chan struct{}) {
	defer close(done)

	var kind worldv3.ServerMessage

	for {
		msg, err := sess.Receive()
		if err == nil {
			err = proto.Unmarshal(msg, &kind)
		}

		c.mu.Lock()

		if err == nil {
			err = c.mirror.Apply(msg)
		}

		if err != nil {
			c.err = err
			c.mu.Unlock()

			return
		}

		switch {
		case kind.GetHello() != nil:
			c.hello, c.kept = true, c.mirror.SequenceSpaceKept()
			c.token = append([]byte(nil), c.mirror.ReconnectToken()...)
		case kind.GetTick() != nil:
			for _, reply := range c.mirror.Replies() {
				c.replies[reply.Seq] = append(c.replies[reply.Seq], reply)
			}
		}

		c.tick, c.ready = c.mirror.Tick(), c.mirror.Ready()
		c.mu.Unlock()
	}
}

func (c *caller) close() {
	if c.cancel == nil {
		return
	}

	c.cancel()
	<-c.done
	c.closeIdle()

	c.cancel = nil
}

func (c *caller) ended() error {
	c.t.Helper()

	select {
	case <-c.done:
	case <-time.After(30 * time.Second):
		require.FailNow(c.t, "a session did not end", "player %d", c.index)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return c.err
}

func (c *caller) hit(seq uint64) {
	c.attack(seq, heroName(c.index))
}

func (c *caller) miss() {
	c.attack(2, "nobody")
}

func (c *caller) attack(seq uint64, target string) {
	c.t.Helper()

	codec, err := wire.CodecFor[AttackPlayerCommand](c.catalog)
	require.NoError(c.t, err)

	payload := codec.Append(nil, &AttackPlayerCommand{TargetNickname: target, Damage: 1})
	require.NoError(c.t, c.sess.Send(seq, c.attackID, payload))
}

func (c *caller) boom(seq uint64) {
	c.t.Helper()

	codec, err := wire.CodecFor[Boom](c.catalog)
	require.NoError(c.t, err)
	require.NoError(c.t, c.sess.Send(seq, c.boomID, codec.Append(nil, &Boom{})))
}

func (c *caller) reply(seq uint64) worldsync.Reply {
	c.t.Helper()

	var got []worldsync.Reply

	require.Eventually(c.t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		got = c.replies[seq]

		return len(got) > 0 || c.err != nil
	}, 30*time.Second, time.Millisecond, "player %d: command %d has no reply", c.index, seq)

	require.Len(c.t, got, 1, "player %d: command %d", c.index, seq)

	return got[0]
}

func (c *caller) at(tick world.TickNum) {
	c.t.Helper()

	require.Eventually(c.t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		return c.ready && c.tick >= tick
	}, 30*time.Second, time.Millisecond, "player %d did not get tick %d", c.index, tick)
}

func (c *caller) said() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.token, c.kept
}

func (c *caller) epoch() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	epoch, _ := c.mirror.StreamEpoch()

	return epoch
}

// -------------------------------------------------------------------------------------------------
// A host that is stepped, and the one that comes after it
// -------------------------------------------------------------------------------------------------

type stepped struct {
	*running

	t       *testing.T
	dir     string
	factory world.Factory
	debug   worldv3connect.DebugServiceClient
	tweaks  []func(*server.Options)
}

func crashOptions(t *testing.T, dir string, factory world.Factory, tweaks ...func(*server.Options)) server.Options {
	t.Helper()

	opts := options(t, dir, factory)
	opts.SnapshotRate = crashSnapshotRate
	opts.KeepSnapshots = 4
	opts.Debug = true

	for _, tweak := range tweaks {
		tweak(&opts)
	}

	return opts
}

func startStepped(t *testing.T, factory world.Factory, tweaks ...func(*server.Options)) *stepped {
	t.Helper()

	s := steppedOn(t, t.TempDir(), factory, tweaks...)

	require.Zero(t, s.now(), "the host ticked before the test stepped it")

	return s
}

func steppedOn(t *testing.T, dir string, factory world.Factory, tweaks ...func(*server.Options)) *stepped {
	t.Helper()

	s := steppedWith(t, dir, factory, crashOptions(t, dir, factory, tweaks...))
	s.tweaks = tweaks

	return s
}

func steppedWith(t *testing.T, dir string, factory world.Factory, opts server.Options) *stepped {
	t.Helper()

	r := boot(t, opts, factory)
	r.host.StartPaused()

	s := &stepped{running: r.start(), t: t, dir: dir, factory: factory}

	debug, closeDebug := debugClient(s.running)
	t.Cleanup(closeDebug)

	s.debug = debug

	return s
}

func (s *stepped) step(ticks int) world.TickNum {
	s.t.Helper()

	resp, err := s.debug.Step(s.t.Context(), request(&worldv3.StepRequest{Ticks: uint32(ticks)}))
	require.NoError(s.t, err)

	return world.TickNum(resp.Msg.GetTickHeight())
}

func (s *stepped) now() world.TickNum {
	s.t.Helper()

	return world.TickNum(state(s.t, s.debug, &worldv3.GetStateRequest{}).GetTickHeight())
}

func (s *stepped) stepTo(tick world.TickNum) {
	s.t.Helper()

	at := s.now()
	require.LessOrEqual(s.t, at, tick)

	if at < tick {
		require.Equal(s.t, tick, s.step(int(tick-at)))
	}
}

func (s *stepped) durable(tick world.TickNum) {
	s.t.Helper()

	require.Eventually(s.t, func() bool {
		got, err := s.host.Durable(s.t.Context())

		return err == nil && got >= tick
	}, 30*time.Second, time.Millisecond, "snapshots are not durable through tick %d", tick)
}

func (s *stepped) snapshotOf(tick world.TickNum) {
	s.t.Helper()

	require.Eventually(s.t, func() bool {
		ticks, err := snapshot.Ticks(s.dir)
		require.NoError(s.t, err)

		return slices.Contains(ticks, tick)
	}, 30*time.Second, time.Millisecond, "snapshot directory has no snapshot of tick %d", tick)
}

func (s *stepped) killed() *running {
	s.t.Helper()

	r, _ := s.killedIn()

	return r
}

func (s *stepped) killedIn() (*running, string) {
	s.t.Helper()

	dir := s.left()

	return s.restartOn(dir), dir
}

func (s *stepped) restartOn(dir string) *running {
	s.t.Helper()

	return serve(s.t, crashOptions(s.t, dir, s.factory, s.tweaks...), s.factory)
}

// left returns a copy of the snapshot directory as it is now: what a killed process leaves on disk.
func (s *stepped) left() string {
	s.t.Helper()

	dir := s.t.TempDir()

	entries, err := os.ReadDir(s.dir)
	require.NoError(s.t, err)

	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == "LOCK" || strings.HasSuffix(entry.Name(), ".tmp") {
			continue
		}

		copyFile(s.t, filepath.Join(s.dir, entry.Name()), filepath.Join(dir, entry.Name()))
	}

	return dir
}

func hostFile(t *testing.T, dir string) map[string]any {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(dir, "host.json"))
	require.NoError(t, err)

	var fields map[string]any

	require.NoError(t, json.Unmarshal(data, &fields))

	return fields
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()

	in, err := os.Open(from)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}

	require.NoError(t, err)

	defer func() { _ = in.Close() }()

	out, err := os.Create(to)
	require.NoError(t, err)

	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())
}

// health returns the hit points of a player's hero, as the host's shard holds them.
func health(t *testing.T, r *running, index int) int64 {
	t.Helper()

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	got := state(t, debug, &worldv3.GetStateRequest{})

	for _, entity := range got.GetEntities() {
		if entity.GetOwner() == string(playerIdentity(index)) {
			return heroHealth(t, r.host.Catalog(), got, entity.GetId()).HP
		}
	}

	require.FailNow(t, "the state has no hero of the player")

	return 0
}

func requireNotRun(t *testing.T, r *running, repeats uint64) {
	t.Helper()

	stats := r.host.SessionStats()

	assert.Zero(t, stats.Admitted, "a repeat ran: %+v", stats)
	assert.Equal(t, repeats, stats.Duplicate, "%+v", stats)
	assert.Equal(t, repeats, stats.Replayed, "%+v", stats)
}

const (
	codeOK       = worldv3.ReplyCode_REPLY_CODE_OK
	codeRejected = worldv3.ReplyCode_REPLY_CODE_REJECTED
	codeInternal = worldv3.ReplyCode_REPLY_CODE_INTERNAL
)

// -------------------------------------------------------------------------------------------------
// Snapshot-backed exactly-once semantics
// -------------------------------------------------------------------------------------------------

// TestRepeatOfACommandInOrBeforeSnapshotIsAnsweredFromMemory: a command ran before or in the last
// snapshot, its reply was lost, and the client sends it again after the restart. It is answered
// with the reply it was first given from snapshot session.Memory, and does not run again.
func TestRepeatOfACommandInOrBeforeSnapshotIsAnsweredFromMemory(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		ran, until world.TickNum
	}{
		{name: "ticks before the snapshot", ran: 3, until: crashSnapshotRate},
		{name: "in the snapshot's own tick", ran: crashSnapshotRate, until: crashSnapshotRate},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			factory := game(2, withSignals)
			first := startStepped(t, factory)
			catalog := first.host.Catalog()

			alice := newCaller(t, 0, catalog).connect(first.url)
			token, _ := alice.said()

			first.stepTo(tc.ran - 1)

			alice.hit(1)
			alice.miss()
			require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 2 },
				30*time.Second, time.Millisecond)
			require.Equal(t, tc.ran, first.step(1))

			hit, missed := alice.reply(1), alice.reply(2)
			require.Equal(t, codeOK, hit.Code)
			require.Equal(t, codeRejected, missed.Code)

			first.stepTo(tc.until)
			first.snapshotOf(tc.until)
			alice.at(tc.until)
			first.durable(tc.until)

			hp := health(t, first.running, 0)
			require.Less(t, hp, int64(heroHP), "the hit landed")

			second := first.killed()

			recovery := second.host.Recovery()
			require.Equal(t, tc.until, recovery.Snapshot)
			require.Equal(t, tc.until, recovery.Tick)

			before := alice.epoch()

			alice.close()
			alice.connect(second.url)

			again, kept := alice.said()
			assert.NotEqual(t, before, alice.epoch(), "a restart is a new stream epoch")
			assert.Equal(t, token, again, "the sequence space is the one the client was in")
			require.True(t, kept)

			alice.hit(1)
			alice.miss()

			assert.Equal(t, hit, alice.reply(1), "the reply the command was first given")
			assert.Equal(t, missed, alice.reply(2), "the reply the command was first given")

			requireNotRun(t, second, 2)
			assert.Equal(t, hp, health(t, second, 0), "the hit landed once")

			// The client goes on counting where it was.
			alice.hit(3)
			assert.Equal(t, codeOK, alice.reply(3).Code)
			assert.Equal(t, uint64(1), second.host.SessionStats().Admitted)
			assert.Less(t, health(t, second, 0), hp)
		})
	}
}

// TestRepeatIsAnsweredFromMemoryAfterTheSecondRestart: session memory restored from a snapshot is
// carried forward into subsequent snapshots across multiple restarts.
func TestRepeatIsAnsweredFromMemoryAfterTheSecondRestart(t *testing.T) {
	t.Parallel()

	factory := game(2, withSignals)
	first := startStepped(t, factory)
	catalog := first.host.Catalog()

	alice := newCaller(t, 0, catalog).connect(first.url)
	token, _ := alice.said()

	first.stepTo(2)
	alice.hit(1)
	alice.miss()
	require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 2 },
		30*time.Second, time.Millisecond)
	first.step(1)

	hit, missed := alice.reply(1), alice.reply(2)
	require.Equal(t, codeOK, hit.Code)
	require.Equal(t, codeRejected, missed.Code)

	first.stepTo(crashSnapshotRate)
	first.snapshotOf(crashSnapshotRate)
	first.durable(crashSnapshotRate)

	second := steppedOn(t, first.left(), factory)
	require.Equal(t, world.TickNum(crashSnapshotRate), second.host.Recovery().Snapshot)

	alice.close()
	alice.connect(second.url)

	again, kept := alice.said()
	require.Equal(t, token, again)
	require.True(t, kept)

	alice.hit(3)
	require.Eventually(t, func() bool { return second.host.SessionStats().Admitted == 1 },
		30*time.Second, time.Millisecond)
	second.step(1)

	third := alice.reply(3)
	require.Equal(t, codeOK, third.Code)

	second.stepTo(2 * crashSnapshotRate)
	second.snapshotOf(2 * crashSnapshotRate)
	alice.at(2 * crashSnapshotRate)
	second.durable(2 * crashSnapshotRate)

	hp := health(t, second.running, 0)

	final := second.killed()
	require.Equal(t, world.TickNum(2*crashSnapshotRate), final.host.Recovery().Snapshot)

	alice.close()
	alice.connect(final.url)

	again, kept = alice.said()
	assert.Equal(t, token, again)
	require.True(t, kept)

	alice.hit(1)
	alice.miss()
	alice.hit(3)

	assert.Equal(t, hit, alice.reply(1))
	assert.Equal(t, missed, alice.reply(2))
	assert.Equal(t, third, alice.reply(3))

	requireNotRun(t, final, 3)
	assert.Equal(t, hp, health(t, final, 0))
}

// TestSequenceSpaceNumbersOutliveTheProcess: a sequence space number is never handed out twice in
// a snapshot history, even when a client's space was allocated right before a crash without ever
// entering a snapshot.
func TestSequenceSpaceNumbersOutliveTheProcess(t *testing.T) {
	t.Parallel()

	factory := game(2, withSignals)
	rarely := func(opts *server.Options) { opts.SnapshotRate = 0 }

	first := startStepped(t, factory, rarely)
	catalog := first.host.Catalog()

	// Alice's space enters a durable snapshot via Step.
	alice := newCaller(t, 0, catalog).connect(first.url)
	aliceToken, _ := alice.said()

	alice.hit(1)
	require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 1 },
		30*time.Second, time.Millisecond)
	first.durable(first.step(1))
	require.Equal(t, codeOK, alice.reply(1).Code)

	// Bob connects after the snapshot: his command never runs before the kill.
	bob := newCaller(t, 1, catalog).connect(first.url)
	bobToken, _ := bob.said()

	bob.hit(1)
	require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 2 },
		30*time.Second, time.Millisecond)

	require.Equal(t, "4097", hostFile(t, first.dir)["next_space"])

	second, dir := first.killedIn()

	// Bob comes back with a token the snapshot knows nothing of: he gets a fresh space above 4096.
	bob.close()
	bob.connect(second.url)

	bobSecond, kept := bob.said()
	require.False(t, kept)
	require.NotEqual(t, bobToken, bobSecond)
	require.Equal(t, "8193", hostFile(t, dir)["next_space"], "the second process reserved the block after the first's")

	// Bob's command never ran: sent again, it runs once.
	bob.hit(1)
	require.Equal(t, codeOK, bob.reply(1).Code)
	require.Equal(t, int64(heroHP)-1, health(t, second, 1))

	// Alice's space is preserved from the snapshot.
	alice.close()
	alice.connect(second.url)

	again, kept := alice.said()
	require.True(t, kept)
	require.Equal(t, aliceToken, again)

	alice.hit(1)
	require.Equal(t, codeOK, alice.reply(1).Code)
	require.Equal(t, int64(heroHP)-1, health(t, second, 0), "her hit landed once, in the first process")

	// Remove next_space from host.json (legacy file): the third process still numbers new spaces
	// above the spaces restored from the clean shutdown snapshot.
	alice.close()
	bob.close()
	require.NoError(t, second.stop())

	fields := hostFile(t, dir)
	delete(fields, "next_space")

	data, err := json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "host.json"), data, 0o600))

	third := serve(t, crashOptions(t, dir, factory, rarely), factory)

	bob.connect(third.url)

	bobThird, kept := bob.said()
	require.True(t, kept)
	require.Equal(t, bobSecond, bobThird)

	fresh := newCaller(t, 0, catalog).connect(third.url)

	freshToken, kept := fresh.said()
	require.False(t, kept)

	for _, earlier := range [][]byte{aliceToken, bobToken, bobSecond} {
		require.NotEqual(t, earlier, freshToken)
	}

	require.Equal(t, "8194", hostFile(t, dir)["next_space"])

	fresh.hit(1)
	require.Equal(t, codeOK, fresh.reply(1).Code)
	require.Equal(t, int64(heroHP)-2, health(t, third, 0))
}
