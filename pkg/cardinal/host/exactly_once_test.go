package host_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/examples/rampage/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// The tests of this file are about one promise: a command a client sends is applied exactly once
// across a crash of the shard's host. Each runs a host on a real journal, stops looking at it at a
// chosen tick, which is all a SIGKILL is to its clients, and boots a second host on a copy of the
// journal directory as it was at that moment: what the process started after the kill would find.
// The first host is paused and stepped through the debug service, so that which tick ran what,
// and where the snapshots fall, does not depend on the machine.

// crashSnapshotEvery is the snapshot interval of these tests' hosts.
const crashSnapshotEvery = 10

// -------------------------------------------------------------------------------------------------
// A client that keeps its sequence space
// -------------------------------------------------------------------------------------------------

// caller is one client instance, as FRAME.md asks one to be: it keeps the stream epoch and the
// reconnect token it was told, names them in its hello, and sends a command again under the
// number it had.
type caller struct {
	t       *testing.T
	index   int
	catalog *wire.Catalog
	// mirror is kept across the client's sessions: its next hello is the mirror's.
	mirror *replica.Mirror

	attackID, boomID, depositID uint32

	mu sync.Mutex
	// replies holds the replies the session that is open has had, by sequence number.
	replies map[uint64][]replica.Reply
	// token and kept are what the open session's hello said.
	token []byte
	kept  bool
	hello bool
	tick  cardinal.TickNum
	ready bool
	err   error

	sess      *transport.ClientSession
	cancel    context.CancelFunc
	done      chan struct{}
	closeIdle func()
}

func newCaller(t *testing.T, index int, catalog *wire.Catalog) *caller {
	t.Helper()

	attack, ok := catalog.ByName("combat.AttackPlayerCommand")
	require.True(t, ok)

	c := &caller{t: t, index: index, catalog: catalog, mirror: replica.NewMirror(catalog), attackID: attack.ID}

	if boom, has := catalog.ByName("trouble.Boom"); has {
		c.boomID = boom.ID
	}

	if deposit, has := catalog.ByName("vault.Deposit"); has {
		c.depositID = deposit.ID
	}

	return c
}

// connect opens a session on the host at url, with the hello the client's mirror gives, and waits
// for its baseline.
func (c *caller) connect(url string) *caller {
	c.t.Helper()

	httpClient, closeIdle := transport.NewH2CClient()
	ctx, cancel := context.WithCancel(context.Background())

	header := http.Header{}
	header.Set(transport.DevPlayerIDHeader, playerName(c.index))

	c.mu.Lock()
	hello := c.mirror.Hello()
	c.replies, c.hello, c.ready, c.err = map[uint64][]replica.Reply{}, false, false, nil
	c.mu.Unlock()

	sess, err := transport.NewClient(httpClient, url).Open(ctx, hello, header)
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

func (c *caller) read(sess *transport.ClientSession, done chan struct{}) {
	defer close(done)

	var kind cardinalv2.ServerMessage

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
		case kind.GetTick() != nil, kind.GetReplies() != nil:
			// A frame's replies, or a reply batch's: the replies to durable commands.
			for _, reply := range c.mirror.Replies() {
				c.replies[reply.Seq] = append(c.replies[reply.Seq], reply)
			}
		}

		c.tick, c.ready = c.mirror.Tick(), c.mirror.Ready()
		c.mu.Unlock()
	}
}

// close ends the client's open session, if it has one.
func (c *caller) close() {
	if c.cancel == nil {
		return
	}

	c.cancel()
	<-c.done
	c.closeIdle()

	c.cancel = nil
}

// ended waits for the open session to end and returns what it ended with.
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

// hit sends the command that takes one point off the client's own hero, under a number.
func (c *caller) hit(seq uint64) {
	c.attack(seq, heroName(c.index))
}

// miss sends an attack on a hero that is not there, which the game rejects.
func (c *caller) miss(seq uint64) {
	c.attack(seq, "nobody")
}

func (c *caller) attack(seq uint64, target string) {
	c.t.Helper()

	codec, err := wire.CodecFor[combat.AttackPlayerCommand](c.catalog)
	require.NoError(c.t, err)

	payload := codec.Append(nil, &combat.AttackPlayerCommand{TargetNickname: target, Damage: 1})
	require.NoError(c.t, c.sess.Send(seq, c.attackID, payload))
}

// boom sends the command whose system panics: its tick aborts.
func (c *caller) boom(seq uint64) {
	c.t.Helper()

	codec, err := wire.CodecFor[Boom](c.catalog)
	require.NoError(c.t, err)
	require.NoError(c.t, c.sess.Send(seq, c.boomID, codec.Append(nil, &Boom{})))
}

// reply waits for the open session's reply to a command and returns it. A session is sent each
// reply once.
func (c *caller) reply(seq uint64) replica.Reply {
	c.t.Helper()

	var got []replica.Reply

	require.Eventually(c.t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		got = c.replies[seq]

		return len(got) > 0 || c.err != nil
	}, 30*time.Second, time.Millisecond, "player %d: command %d has no reply", c.index, seq)

	require.Len(c.t, got, 1, "player %d: command %d", c.index, seq)

	return got[0]
}

// at waits until the open session has applied a tick.
func (c *caller) at(tick cardinal.TickNum) {
	c.t.Helper()

	require.Eventually(c.t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		return c.ready && c.tick >= tick
	}, 30*time.Second, time.Millisecond, "player %d did not get tick %d", c.index, tick)
}

// said returns what the open session's hello said: the reconnect token, and whether the client
// goes on in the sequence space it was in.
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

// stepped is a host whose ticks the test runs one by one.
type stepped struct {
	*running

	t     *testing.T
	dir   string
	mods  []cardinal.ModuleDef
	debug cardinalv2connect.DebugServiceClient
	// tweaks change the options of this host and of the hosts that restart from its directory.
	tweaks []func(*host.Options)
}

// crashOptions returns the options of these tests' hosts on dir, as tweaks change them.
func crashOptions(t *testing.T, dir string, mods []cardinal.ModuleDef, tweaks ...func(*host.Options)) host.Options {
	t.Helper()

	opts := options(t, dir, mods)
	opts.SnapshotEvery = crashSnapshotEvery
	opts.KeepSnapshots = -1
	opts.Debug = true

	for _, tweak := range tweaks {
		tweak(&opts)
	}

	return opts
}

// startStepped serves a host on an empty directory, paused from before its first tick.
func startStepped(t *testing.T, mods []cardinal.ModuleDef, tweaks ...func(*host.Options)) *stepped {
	t.Helper()

	s := steppedOn(t, t.TempDir(), mods, tweaks...)

	require.Zero(t, s.now(), "the host ticked before the test stepped it")

	return s
}

// steppedOn serves a host on a journal directory, paused from before the first tick it runs live.
func steppedOn(t *testing.T, dir string, mods []cardinal.ModuleDef, tweaks ...func(*host.Options)) *stepped {
	t.Helper()

	s := steppedWith(t, dir, mods, crashOptions(t, dir, mods, tweaks...))
	s.tweaks = tweaks

	return s
}

// steppedWith is steppedOn for a host whose options the test has set.
func steppedWith(t *testing.T, dir string, mods []cardinal.ModuleDef, opts host.Options) *stepped {
	t.Helper()

	r := boot(t, opts, mods)
	r.host.StartPaused()

	s := &stepped{running: r.start(), t: t, dir: dir, mods: mods}

	debug, closeDebug := debugClient(s.running)
	t.Cleanup(closeDebug)

	s.debug = debug

	return s
}

// step runs ticks and returns the tick the shard is at.
func (s *stepped) step(ticks int) cardinal.TickNum {
	s.t.Helper()

	resp, err := s.debug.Step(s.t.Context(), request(&cardinalv2.StepRequest{Ticks: uint32(ticks)}))
	require.NoError(s.t, err)

	return cardinal.TickNum(resp.Msg.GetTickHeight())
}

// now returns the tick the shard is at.
func (s *stepped) now() cardinal.TickNum {
	s.t.Helper()

	return cardinal.TickNum(state(s.t, s.debug, &cardinalv2.GetStateRequest{}).GetTickHeight())
}

// stepTo runs ticks until the shard is at a tick.
func (s *stepped) stepTo(tick cardinal.TickNum) {
	s.t.Helper()

	at := s.now()
	require.LessOrEqual(s.t, at, tick)

	if at < tick {
		require.Equal(s.t, tick, s.step(int(tick-at)))
	}
}

// durable waits until the journal has a tick: from then on a copy of its directory holds
// everything up to that tick. A frame says nothing of that: a session has the frame of a tick
// before the journal has the tick.
func (s *stepped) durable(tick cardinal.TickNum) {
	s.t.Helper()

	require.Eventually(s.t, func() bool {
		got, err := s.host.Durable(s.t.Context())

		return err == nil && got >= tick
	}, 30*time.Second, time.Millisecond, "the journal does not have tick %d", tick)
}

// snapshotOf waits until the journal has stored the snapshot of a tick.
func (s *stepped) snapshotOf(tick cardinal.TickNum) {
	s.t.Helper()

	require.Eventually(s.t, func() bool {
		entries, err := os.ReadDir(s.dir)
		require.NoError(s.t, err)

		for _, entry := range entries {
			if stored, isSnapshot := snapshotTick(entry.Name()); isSnapshot && stored == tick {
				return true
			}
		}

		return false
	}, 30*time.Second, time.Millisecond, "the journal has no snapshot of tick %d", tick)
}

// snapshotTick returns the tick of the snapshot a file of a journal directory holds, and whether
// the file is a snapshot.
func snapshotTick(name string) (cardinal.TickNum, bool) {
	digits, isSnapshot := strings.CutSuffix(name, ".snap")
	if !isSnapshot {
		return 0, false
	}

	tick, err := strconv.ParseUint(digits, 10, 64)

	return cardinal.TickNum(tick), err == nil
}

// killed boots a second host on a copy of the journal directory as it is now, and serves it: the
// process that is started after this one was killed. The first host is not looked at again.
func (s *stepped) killed() *running {
	s.t.Helper()

	r, _ := s.killedIn()

	return r
}

// killedIn is killed, and returns the second host's journal directory with it.
func (s *stepped) killedIn() (*running, string) {
	s.t.Helper()

	dir := s.left()

	return s.restartOn(dir), dir
}

// restartOn boots a second host on a journal directory left behind by this one, and serves it.
func (s *stepped) restartOn(dir string) *running {
	s.t.Helper()

	return serve(s.t, crashOptions(s.t, dir, s.mods, s.tweaks...), s.mods)
}

// left returns a copy of the journal directory as it is now: what the process leaves behind when
// it is killed. The copy has no snapshot of the ticks in before.
func (s *stepped) left(before ...cardinal.TickNum) string {
	s.t.Helper()

	dir := s.t.TempDir()

	entries, err := os.ReadDir(s.dir)
	require.NoError(s.t, err)

	for _, entry := range entries {
		// The lock is the living process's. A snapshot still being written is a temporary file
		// the journal renames when it is done, and removes when it opens: a kill leaves nothing
		// of it the next process reads.
		if entry.IsDir() || entry.Name() == "LOCK" || strings.HasSuffix(entry.Name(), ".tmp") {
			continue
		}

		if tick, isSnapshot := snapshotTick(entry.Name()); isSnapshot && slices.Contains(before, tick) {
			continue
		}

		copyFile(s.t, filepath.Join(s.dir, entry.Name()), filepath.Join(dir, entry.Name()))
	}

	return dir
}

// diedIn returns a copy of the journal directory as a process leaves it that is killed inside its
// last tick, which is tick: the log has the tick's record and not its commit record, and there is
// no snapshot of the tick, which the journal writes after both. A recovery runs such a tick again
// as a live tick. The process had sent its clients nothing of the tick; the test's client was
// sent the tick, since the host it ran on went on to make it durable, and the tick run again
// gives the same replies.
func (s *stepped) diedIn(tick cardinal.TickNum) string {
	s.t.Helper()

	dir := s.left(tick)
	cutTheCommit(s.t, dir, tick)

	return dir
}

// cutTheCommit cuts the commit record of tick off the end of the log in dir, which must end with
// it. The layout is the journal's, as openTheTail reads it.
func cutTheCommit(t *testing.T, dir string, tick cardinal.TickNum) {
	t.Helper()

	const (
		header     = 8 // A frame is a 4-byte length, a 4-byte CRC-32C of the payload, and the payload.
		kindCommit = 7 // The first byte of a commit record's payload, which the tick follows.
	)

	segments, err := filepath.Glob(filepath.Join(dir, "*.seg"))
	require.NoError(t, err)
	require.NotEmpty(t, segments)

	path := segments[len(segments)-1]

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	last, at := -1, 0
	for at+header <= len(data) {
		last = at
		at += header + int(binary.LittleEndian.Uint32(data[at:]))
	}

	require.Equal(t, len(data), at, "the log ends with a torn frame")
	require.Positive(t, last, "the last segment holds nothing after its header")

	payload := data[last+header:]
	require.Equal(t, byte(kindCommit), payload[0], "the log does not end with a commit record")

	committed, _ := binary.Uvarint(payload[1:])
	require.Equal(t, uint64(tick), committed, "the log ends with the commit record of another tick")
	require.NoError(t, os.WriteFile(path, data[:last], 0o600))
}

// hostFile reads the host's own file of a journal directory.
func hostFile(t *testing.T, dir string) map[string]any {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(dir, "host.json"))
	require.NoError(t, err)

	var fields map[string]any

	require.NoError(t, json.Unmarshal(data, &fields))

	return fields
}

// copyFile copies a file of a living journal. A file the journal removed after its directory was
// read is left out, as a kill after the removal would leave it out.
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

	got := state(t, debug, &cardinalv2.GetStateRequest{})

	for _, entity := range got.GetEntities() {
		if entity.GetOwner() == string(playerIdentity(index)) {
			return int64(heroHealth(t, r.host.Catalog(), got, entity.GetId()).HP)
		}
	}

	require.FailNow(t, "the state has no hero of the player")

	return 0
}

// requireNotRun checks that the host answered repeats from memory and handed no command to a
// tick.
func requireNotRun(t *testing.T, r *running, repeats uint64) {
	t.Helper()

	stats := r.host.SessionStats()

	assert.Zero(t, stats.Admitted, "a repeat ran: %+v", stats)
	assert.Equal(t, repeats, stats.Duplicate, "%+v", stats)
	assert.Equal(t, repeats, stats.Replayed, "%+v", stats)
}

const (
	codeOK       = cardinalv2.ReplyCode_REPLY_CODE_OK
	codeRejected = cardinalv2.ReplyCode_REPLY_CODE_REJECTED
	codeInternal = cardinalv2.ReplyCode_REPLY_CODE_INTERNAL
)

// -------------------------------------------------------------------------------------------------
// The three cases
// -------------------------------------------------------------------------------------------------

// TestRepeatOfACommandFromBeforeTheSnapshotIsAnsweredFromMemory: a command ran before the last
// snapshot, its reply was lost, and the client sends it again after the restart. It is answered
// with the reply it was first given, and does not run.
//
// The recovery starts from a snapshot taken after the command ran and replays nothing that holds
// it, so the answer can only come from what the snapshot keeps of the session service's memory.
// The second case is the one the order of things inside a snapshot tick decides: the command runs
// in the snapshot's own tick, whose snapshot is encoded before the host has seen the tick's
// replies.
func TestRepeatOfACommandFromBeforeTheSnapshotIsAnsweredFromMemory(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		// ran is the tick the commands run in, and until the tick the first host is at when it is
		// killed.
		ran, until cardinal.TickNum
		// replayed is how many ticks the second host runs again.
		replayed int
	}{
		{name: "ticks before the snapshot", ran: 3, until: crashSnapshotEvery + 2, replayed: 2},
		{name: "in the snapshot's own tick", ran: crashSnapshotEvery, until: crashSnapshotEvery, replayed: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mods := game(2, transport.Module(), host.DebugModule())
			first := startStepped(t, mods)
			catalog := first.host.Catalog()

			alice := newCaller(t, 0, catalog).connect(first.url)
			token, _ := alice.said()

			first.stepTo(tc.ran - 1)

			alice.hit(1)
			alice.miss(2)
			require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 2 },
				30*time.Second, time.Millisecond)
			require.Equal(t, tc.ran, first.step(1))

			hit, missed := alice.reply(1), alice.reply(2)
			require.Equal(t, codeOK, hit.Code)
			require.Equal(t, codeRejected, missed.Code)

			first.stepTo(tc.until)
			first.snapshotOf(crashSnapshotEvery)

			// The copy holds everything up to the tick the journal has.
			alice.at(tc.until)
			first.durable(tc.until)

			hp := health(t, first.running, 0)
			require.Less(t, hp, int64(heroHP), "the hit landed")

			second := first.killed()

			recovery := second.host.Recovery()
			require.Equal(t, cardinal.TickNum(crashSnapshotEvery), recovery.Snapshot)
			require.GreaterOrEqual(t, recovery.Snapshot, tc.ran, "the commands ran before the snapshot was taken")
			require.Equal(t, tc.until, recovery.Tick)
			require.Equal(t, tc.replayed, recovery.Replayed)

			// The client comes back with what it held. The reply to neither command reached it, as
			// far as the shard can tell, and it sends both again.
			before := alice.epoch()

			alice.close()
			alice.connect(second.url)

			again, kept := alice.said()
			assert.NotEqual(t, before, alice.epoch(), "a restart is a new stream epoch")
			assert.Equal(t, token, again, "the sequence space is the one the client was in")
			require.True(t, kept)

			alice.hit(1)
			alice.miss(2)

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

// TestSequenceSpaceStartedAfterTheSnapshotIsRecovered: a client instance started a new sequence
// space after the last snapshot and ran commands in it. After the restart its numbers are
// deduplicated in that space, and the numbers of the space before it, which the snapshot holds
// under the same identity, are not taken for them.
func TestSequenceSpaceStartedAfterTheSnapshotIsRecovered(t *testing.T) {
	t.Parallel()

	mods := game(2, transport.Module(), host.DebugModule())
	first := startStepped(t, mods)
	catalog := first.host.Catalog()

	// The first instance, before the snapshot: its number 1 is rejected and its numbers 2 and 3
	// land.
	const before = 3

	old := newCaller(t, 0, catalog).connect(first.url)
	oldToken, _ := old.said()

	old.miss(1)
	old.hit(2)
	old.hit(3)
	require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == before },
		30*time.Second, time.Millisecond)
	first.step(1)
	require.Equal(t, codeRejected, old.reply(1).Code)
	require.Equal(t, codeOK, old.reply(2).Code)
	require.Equal(t, codeOK, old.reply(3).Code)

	first.stepTo(crashSnapshotEvery)
	first.snapshotOf(crashSnapshotEvery)

	// The second instance of the same identity starts after the snapshot. It has no token, so its
	// numbers are a new space's, and they run the other way round: 1 lands and 2 is rejected.
	fresh := newCaller(t, 0, catalog).connect(first.url)
	freshToken, kept := fresh.said()

	require.False(t, kept)
	require.NotEqual(t, oldToken, freshToken)
	require.Error(t, old.ended(), "the first instance was replaced")

	fresh.hit(1)
	fresh.miss(2)
	require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == before+2 },
		30*time.Second, time.Millisecond)

	ran := first.step(1)
	landed, rejected := fresh.reply(1), fresh.reply(2)

	require.Equal(t, codeOK, landed.Code)
	require.Equal(t, codeRejected, rejected.Code)
	fresh.at(ran)
	first.durable(ran)

	hp := health(t, first.running, 0)

	second := first.killed()

	recovery := second.host.Recovery()
	require.Equal(t, cardinal.TickNum(crashSnapshotEvery), recovery.Snapshot)
	require.Greater(t, ran, recovery.Snapshot, "the new space's commands ran after the snapshot was taken")
	require.Equal(t, ran, recovery.Tick)

	// The instance of the new space comes back: its space is there, and its numbers are answered
	// with its own replies, not with the ones the space before it gave the same numbers.
	fresh.close()
	fresh.connect(second.url)

	again, kept := fresh.said()
	assert.Equal(t, freshToken, again)
	require.True(t, kept)

	fresh.hit(1)
	fresh.miss(2)

	assert.Equal(t, landed, fresh.reply(1))
	assert.Equal(t, rejected, fresh.reply(2))

	requireNotRun(t, second, 2)
	assert.Equal(t, hp, health(t, second, 0), "each hit landed once")

	// Its number 3 is a new command: the space before it had a 3 as well, which landed, and this
	// one is not taken for that one. It runs, and is rejected.
	fresh.miss(3)
	assert.Equal(t, codeRejected, fresh.reply(3).Code)
	assert.Equal(t, uint64(1), second.host.SessionStats().Admitted)

	// The instance of the space before comes back with its token. That space was replaced: it is
	// told another one, and what it sends is counted from 1 there, and runs.
	fresh.close()
	old.connect(second.url)

	replaced, kept := old.said()
	assert.False(t, kept)
	assert.NotEqual(t, oldToken, replaced)
	assert.NotEqual(t, freshToken, replaced)

	old.hit(1)
	assert.Equal(t, codeOK, old.reply(1).Code)
	assert.Equal(t, uint64(2), second.host.SessionStats().Admitted)
	assert.Less(t, health(t, second, 0), hp)
}

// TestRepeatOfACommandOfAnAbortedTickIsAnsweredInternal: a command was in a tick that aborted, and
// was answered INTERNAL with every other command of that tick. Sent again after the restart, each
// is answered INTERNAL from memory and does not run: neither the one that made the tick abort,
// which would abort another, nor the one that only shared its tick.
//
// The aborted tick reaches the second host in each of the ways a recovery can meet one: as a tick
// it replays from the log, where the log says that the attempt aborted; as the log's last record,
// which it runs again as a live tick when the process died inside the tick; and in the snapshot it
// starts from.
func TestRepeatOfACommandOfAnAbortedTickIsAnsweredInternal(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		// until is the tick the first host is at when it is killed, and snapshot the tick of the
		// snapshot the second starts from. The tick that aborts is 3. inTick is set when the first
		// host dies inside its last tick, before the tick's commit record reaches the disk.
		until, snapshot cardinal.TickNum
		inTick          bool
	}{
		{name: "replayed from the log", until: 6},
		{name: "the last record, run again", until: 3, inTick: true},
		{name: "before the snapshot", until: crashSnapshotEvery + 1, snapshot: crashSnapshotEvery},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const aborts = cardinal.TickNum(3)

			mods := game(2, transport.Module(), host.DebugModule(), troubleModule())
			first := startStepped(t, mods)
			catalog := first.host.Catalog()

			alice := newCaller(t, 0, catalog).connect(first.url)
			token, _ := alice.said()

			first.stepTo(aborts - 1)

			alice.hit(1)
			alice.boom(2)
			require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 2 },
				30*time.Second, time.Millisecond)
			require.Equal(t, aborts, first.step(1))

			bystander, culprit := alice.reply(1), alice.reply(2)
			require.Equal(t, codeInternal, bystander.Code)
			require.Equal(t, codeInternal, culprit.Code)

			first.stepTo(tc.until)

			if tc.snapshot != 0 {
				first.snapshotOf(tc.snapshot)
			}

			alice.at(tc.until)
			first.durable(tc.until)
			require.Equal(t, int64(heroHP), health(t, first.running, 0), "the hit did not land: its tick aborted")

			dir := first.left()
			if tc.inTick {
				dir = first.diedIn(tc.until)
			}

			second := first.restartOn(dir)

			// The log's last record is run again when the log has no commit record for it: the
			// process may have died inside its tick. With one, it is replayed and checked.
			recovery := second.host.Recovery()
			require.Equal(t, tc.until, recovery.Tick)
			require.Equal(t, tc.snapshot, recovery.Snapshot)
			require.Equal(t, tc.inTick, recovery.Rerun)
			require.Nil(t, recovery.Halt)

			alice.close()
			alice.connect(second.url)

			again, kept := alice.said()
			assert.Equal(t, token, again)
			require.True(t, kept)

			alice.hit(1)
			alice.boom(2)

			assert.Equal(t, bystander, alice.reply(1))
			assert.Equal(t, culprit, alice.reply(2))

			requireNotRun(t, second, 2)
			assert.Equal(t, int64(heroHP), health(t, second, 0), "the hit never landed")
		})
	}
}

// TestRepeatIsAnsweredFromMemoryAfterTheSecondRestart: the memory a recovery rebuilds is the next
// process's to store, and the process after that one reads it back.
//
// The first host dies inside a snapshot tick: its log has the tick's record and not its commit
// record, and its directory has no snapshot of it. The second host runs that tick again, as the
// log's last record, and takes the tick's snapshot inside its recovery, before it has a session
// service: what there is to store is the memory the recovery has rebuilt so far, the tick's own
// replies included. The third host starts from a snapshot the second took, either that one or one
// of a tick the second ran live, and answers the repeats of commands the first host and the
// second ran.
func TestRepeatIsAnsweredFromMemoryAfterTheSecondRestart(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		// until is the tick the second host is at when it is killed, and snapshot the tick of the
		// snapshot the third starts from.
		until, snapshot cardinal.TickNum
	}{
		{name: "from the snapshot the recovery took", until: crashSnapshotEvery + 2, snapshot: crashSnapshotEvery},
		{name: "from a snapshot of a live tick", until: 2*crashSnapshotEvery + 1, snapshot: 2 * crashSnapshotEvery},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const last = cardinal.TickNum(crashSnapshotEvery)

			mods := game(2, transport.Module(), host.DebugModule())
			first := startStepped(t, mods)
			catalog := first.host.Catalog()

			alice := newCaller(t, 0, catalog).connect(first.url)
			token, _ := alice.said()

			// Command 1 lands in an early tick, and command 2 is rejected in the snapshot tick.
			first.stepTo(2)
			alice.hit(1)
			require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 1 },
				30*time.Second, time.Millisecond)
			first.step(1)

			hit := alice.reply(1)
			require.Equal(t, codeOK, hit.Code)

			first.stepTo(last - 1)
			alice.miss(2)
			require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 2 },
				30*time.Second, time.Millisecond)
			require.Equal(t, last, first.step(1))

			missed := alice.reply(2)
			require.Equal(t, codeRejected, missed.Code)

			// The journal has the tick: its record and its commit record are in the log. The copy cuts
			// the commit record off, and leaves the snapshot out.
			alice.at(last)
			first.durable(last)

			second := steppedOn(t, first.diedIn(last), mods)

			recovery := second.host.Recovery()
			require.Zero(t, recovery.Snapshot)
			require.Equal(t, last, recovery.Tick)
			require.True(t, recovery.Rerun, "the snapshot tick was run again")

			second.snapshotOf(last)

			// The client comes back to the second host, and runs a third command there.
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

			second.stepTo(tc.until)
			second.snapshotOf(tc.snapshot)
			alice.at(tc.until)
			second.durable(tc.until)

			hp := health(t, second.running, 0)

			final := second.killed()

			recovery = final.host.Recovery()
			require.Equal(t, tc.snapshot, recovery.Snapshot, "a snapshot the second host took")
			require.Equal(t, tc.until, recovery.Tick)

			alice.close()
			alice.connect(final.url)

			again, kept = alice.said()
			assert.Equal(t, token, again, "the sequence space is the one the client was in")
			require.True(t, kept)

			alice.hit(1)
			alice.miss(2)
			alice.hit(3)

			assert.Equal(t, hit, alice.reply(1), "the reply the first host gave")
			assert.Equal(t, missed, alice.reply(2), "the reply the first host gave in the tick the second ran again")
			assert.Equal(t, third, alice.reply(3), "the reply the second host gave")

			requireNotRun(t, final, 3)
			assert.Equal(t, hp, health(t, final, 0), "each hit landed once")
		})
	}
}

// TestSequenceSpaceNumbersOutliveTheProcess: the number of a sequence space is never handed out
// twice in a journal's history, whenever the process dies. A space whose every command was lost
// with its process is in no log, so nothing in the log says that its number was taken, and its
// client still holds the token. The host records the numbers it may hand out in its journal
// directory before it hands one out, and the next process starts above them: the token that was
// lost names nothing there, and the client that holds it is told so, not served in the space of
// whoever was given the number next.
func TestSequenceSpaceNumbersOutliveTheProcess(t *testing.T) {
	t.Parallel()

	mods := game(2, transport.Module(), host.DebugModule())

	// The hosts take snapshots no more often than by default. A crash test's host takes one every
	// ten ticks, for the tests that step it to one; this test's later hosts serve live, where that
	// is forty a second. On a disk under load the second host's stop then spent more than the
	// shutdown's bound syncing its journal, and about a fifth of a second without them. Nothing
	// this test checks needs a snapshot of a tick of its choosing.
	rarely := func(opts *host.Options) { opts.SnapshotEvery = 0 }

	first := startStepped(t, mods, rarely)
	catalog := first.host.Catalog()

	// Alice's space is in the journal: a command of it ran in a tick the journal keeps.
	alice := newCaller(t, 0, catalog).connect(first.url)
	aliceToken, _ := alice.said()

	alice.hit(1)
	require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 1 },
		30*time.Second, time.Millisecond)
	first.durable(first.step(1))
	require.Equal(t, codeOK, alice.reply(1).Code)

	// Bob's is not: his first command is still waiting for a tick when the process dies.
	bob := newCaller(t, 1, catalog).connect(first.url)
	bobToken, _ := bob.said()

	bob.hit(1)
	require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 2 },
		30*time.Second, time.Millisecond)

	// The numbers the first process may have handed out are on disk: a block of them.
	require.Equal(t, "4097", hostFile(t, first.dir)["next_space"])

	second, dir := first.killedIn()

	// Bob comes back with a token the journal knows nothing of. He is told another, and not the
	// number he had: a server that counted on from the highest space its journal brought back
	// would have given him that very number, and told him that nothing was lost.
	bob.close()
	bob.connect(second.url)

	bobSecond, kept := bob.said()
	require.False(t, kept)
	require.NotEqual(t, bobToken, bobSecond)
	require.Equal(t, "8193", hostFile(t, dir)["next_space"], "the second process reserved the block after the first's")

	// His command never ran. Sent again, it runs now, once.
	bob.hit(1)
	require.Equal(t, codeOK, bob.reply(1).Code)
	require.Equal(t, int64(heroHP)-1, health(t, second, 1))

	// Alice's space is where it was.
	alice.close()
	alice.connect(second.url)

	again, kept := alice.said()
	require.True(t, kept)
	require.Equal(t, aliceToken, again)

	alice.hit(1)
	require.Equal(t, codeOK, alice.reply(1).Code)
	require.Equal(t, int64(heroHP)-1, health(t, second, 0), "her hit landed once, in the first process")

	// The second process stops, and its host file is put back as a build from before the field
	// would write it: with no record of the numbers. The spaces of alice and bob are in the
	// journal all the same, and the third process numbers its spaces above them.
	alice.close()
	bob.close()
	require.NoError(t, second.stop())

	fields := hostFile(t, dir)
	delete(fields, "next_space")

	data, err := json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "host.json"), data, 0o600))

	third := serve(t, crashOptions(t, dir, mods, rarely), mods)

	bob.connect(third.url)

	bobThird, kept := bob.said()
	require.True(t, kept, "bob's second space had a command in the journal")
	require.Equal(t, bobSecond, bobThird)

	// An instance of alice that has just started is given a space of its own, which is none of
	// the three there have been.
	fresh := newCaller(t, 0, catalog).connect(third.url)

	freshToken, kept := fresh.said()
	require.False(t, kept)

	for _, earlier := range [][]byte{aliceToken, bobToken, bobSecond} {
		require.NotEqual(t, earlier, freshToken)
	}

	// The file says again what is taken: every number up to bob's, and a block above it.
	require.Equal(t, "8194", hostFile(t, dir)["next_space"])

	fresh.hit(1)
	require.Equal(t, codeOK, fresh.reply(1).Code)
	require.Equal(t, int64(heroHP)-2, health(t, third, 0), "the new instance's number 1 is a new command")
}
