package fullstack_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica/replicatest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/shard/game"
)

// build returns a shard of the setup in this process, with its catalog: the same modules, lock
// and codecs the binary has.
func (s setup) build(tb testing.TB) (*cardinal.Shard, *wire.Catalog) {
	tb.Helper()

	mods, err := game.Modules(s.config())
	require.NoError(tb, err)

	shard, catalog, err := game.Bind(s.shardOptions(tb), mods)
	require.NoError(tb, err)

	return shard, catalog
}

// issued names one command: who sent it and the number it gave it.
type issued struct {
	sender cardinal.Identity
	seq    uint64
}

// A shard that remembers its senders across a restart logs a command of a client that was told
// its sequence space under a number that is marked, with the space above the client's own number
// (see FRAME.md, "Commands"). A number that is not marked is the client's as it stands: every
// number in the journal of a shard that keeps no spaces, and the numbers of a client from before
// the token in any journal.
const (
	// clientSeqBits is how many bits of a marked number are the client's.
	clientSeqBits = 32
	// spacedBit marks a logged number that carries a sequence space.
	spacedBit = 1 << 63
)

// counted takes the number a command was logged under apart: the client's own number, and the
// sequence space the shard counted it in, or zero.
func counted(logged uint64) (uint64, uint64) {
	if logged&spacedBit == 0 {
		return logged, 0
	}

	return logged & (1<<clientSeqBits - 1), (logged &^ spacedBit) >> clientSeqBits
}

// outcome is how a command ended in a tick the journal has.
type outcome struct {
	tick cardinal.TickNum
	code cardinal.ReplyCode
	// space is the sequence space the shard counted the command in, or zero in the journal of a
	// shard that does not log it.
	space uint64
}

// replayed is what a replay of a journal in this process found.
type replayed struct {
	first, last cardinal.TickNum
	// digests holds the digest after every replayed tick.
	digests map[cardinal.TickNum]uint64
	// ran holds the outcome of every command in the journal, by command. A command that was sent
	// again to a shard that had been started again may be there twice.
	ran map[issued][]outcome
}

// replayJournal replays the journal in dir from its first tick to its last, on a shard of this
// process, and calls visit, when set, after every tick with the shard as the tick left it.
//
// The replay is strict: a record written under another schema or another configuration fails it,
// where the default is to run such a record without checking its digest. So a setup that is not
// the one the journal was recorded under cannot pass for it. Every tick's digest is checked
// against the one the journal recorded.
func replayJournal(
	tb testing.TB, s setup, dir string, visit func(res cardinal.TickResult, shard *cardinal.Shard),
) *replayed {
	tb.Helper()

	out, err := replayAllBut(tb, s, dir, 0, visit)
	require.NoError(tb, err, "the journal does not replay")

	return out
}

// replayLeft replays the journal directory a killed process left behind, which no process has
// recovered. It reports whether the outcome of the log's last record was open.
//
// The journal logs a tick's record before the tick runs, and a marker when the tick aborts. A
// process that is killed in between leaves a record that says nothing of the abort. A replay runs
// that tick, the tick aborts, and the journal reports an open tail (journal.ErrOpenTail) and not
// a divergence: every tick before it was reproduced. A recovery runs the log's last record again
// as a live tick. So the last tick is left out here when that is what the replay finds, and the
// caller checks the tick in the journal the next process went on with.
func replayLeft(tb testing.TB, s setup, dir string) (*replayed, bool) {
	tb.Helper()

	out, err := replayAllBut(tb, s, dir, 0, nil)
	if !errors.Is(err, journal.ErrOpenTail) {
		require.NoError(tb, err, "what the killed process left does not replay")

		return out, false
	}

	require.Len(tb, out.digests, int(out.last-out.first), "the replay stopped before the log's last tick")

	return out, true
}

// requireAborted checks that a replayed journal says a tick aborted: the tick had commands, and
// each was answered as an aborted tick's commands are.
func requireAborted(tb testing.TB, in *replayed, tick cardinal.TickNum) {
	tb.Helper()

	commands := 0

	for _, outcomes := range in.ran {
		for _, o := range outcomes {
			if o.tick != tick {
				continue
			}

			commands++

			require.Equal(tb, cardinal.CodeInternal, o.code, "a command of tick %d", tick)
		}
	}

	require.Positive(tb, commands, "tick %d aborted with no command in it", tick)
}

// replayAllBut replays a journal from its first tick to its last, less the last drop ticks, and
// returns the error of the replay. In what it returns, last is the journal's last tick, replayed
// or not.
func replayAllBut(
	tb testing.TB, s setup, dir string, drop cardinal.TickNum,
	visit func(res cardinal.TickResult, shard *cardinal.Shard),
) (*replayed, error) {
	tb.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	shard, catalog := s.build(tb)

	storage, err := journal.NewFileStorage(dir)
	require.NoError(tb, err)

	log, err := journal.Open(storage, journal.Options{
		Catalog: catalog, Lock: game.WireLock(), Shard: s.shardOptions(tb), ModuleConfig: s.config().Encode(),
		Strict: true,
	})
	require.NoError(tb, err)

	defer func() { require.NoError(tb, log.Close(ctx)) }()

	out := &replayed{digests: map[cardinal.TickNum]uint64{}, ran: map[issued][]outcome{}}

	out.first, out.last, err = log.Range(ctx)
	require.NoError(tb, err)
	require.Equal(tb, cardinal.TickNum(1), out.first, "the journal has every snapshot, and so every tick")

	require.Greater(tb, out.last, drop, "the journal is this short")

	err = log.Replay(shard, out.first, out.last-drop, func(res cardinal.TickResult) {
		out.digests[res.Tick] = res.Digest

		for _, reply := range res.Replies {
			// What the host admits of its own, the session signals, has no number.
			if reply.Seq == 0 {
				continue
			}

			seq, space := counted(reply.Seq)

			key := issued{sender: reply.Sender, seq: seq}
			out.ran[key] = append(out.ran[key], outcome{tick: res.Tick, code: reply.Code, space: space})
		}

		if visit != nil {
			visit(res, shard)
		}
	})
	if err != nil {
		return out, err //nolint:wrapcheck // the journal's own error, which the caller reads
	}

	require.Len(tb, out.digests, int(out.last-drop-out.first)+1)

	return out, nil
}

// commands returns how many commands the journal ran, counting one that ran twice twice.
func (r *replayed) commands() int {
	n := 0
	for _, outcomes := range r.ran {
		n += len(outcomes)
	}

	return n
}

// visible returns what a player may see of a shard's state.
func visible(shard *cardinal.Shard, catalog *wire.Catalog, player int) replicatest.State {
	return replicatest.Visible(shard, catalog, playerIdentity(player), replica.AllEntities())
}

// sample is what one session of a player held at a sampled tick.
type sample struct {
	player int
	held   replicatest.State
}

// checker compares what the players' mirrors held with the replayed journal, tick by tick as the
// replay passes them.
type checker struct {
	t       testing.TB
	catalog *wire.Catalog
	// samples are the players' samples of the ticks the journal has, by tick.
	samples map[cardinal.TickNum][]sample
	// tail holds, for the last ticks of the journal back to the last one on which every table was
	// flushed, what each player may see.
	tail     map[cardinal.TickNum][]replicatest.State
	tailFrom cardinal.TickNum
	players  int

	compared int
}

// newChecker gathers the players' samples. limits says, for every stream epoch but the last, the
// last tick of it that the journal has: the tick the next process recovered to. What a session
// saw after that is of ticks that were lost with the process, and is compared with nothing.
func newChecker(
	tb testing.TB, catalog *wire.Catalog, players []*player, limits map[uint64]cardinal.TickNum,
	last cardinal.TickNum,
) (*checker, int) {
	tb.Helper()

	c := &checker{
		t: tb, catalog: catalog, players: len(players),
		samples: map[cardinal.TickNum][]sample{}, tail: map[cardinal.TickNum][]replicatest.State{},
		// A table declared with SyncEvery(n) is flushed on the ticks n divides.
		tailFrom: last - last%arena.HeadingEvery,
	}

	lost := 0

	for i, p := range players {
		p.mu.Lock()

		for where, held := range p.samples {
			if limit, limited := limits[where.epoch]; limited && where.tick > limit {
				lost += len(held)

				continue
			}

			for _, state := range held {
				c.samples[where.tick] = append(c.samples[where.tick], sample{player: i, held: state})
			}
		}

		p.mu.Unlock()
	}

	return c, lost
}

// visit is the replay's callback.
func (c *checker) visit(res cardinal.TickResult, shard *cardinal.Shard) {
	want := map[int]replicatest.State{}

	for _, s := range c.samples[res.Tick] {
		state, ok := want[s.player]
		if !ok {
			state = visible(shard, c.catalog, s.player)
			want[s.player] = state
		}

		require.Empty(c.t, replicatest.Diff(c.catalog, state, s.held), "player %d at tick %d", s.player, res.Tick)

		c.compared++
	}

	delete(c.samples, res.Tick)

	if res.Tick >= c.tailFrom {
		states := make([]replicatest.State, c.players)
		for i := range states {
			states[i] = visible(shard, c.catalog, i)
		}

		c.tail[res.Tick] = states
	}
}

// requireEnd checks what a player's mirror held when the shard stopped, at the journal's last
// tick, against what the player may see of the replayed state.
//
// Everything must be the same, except that a row of the arena's Heading table, which is sent
// every few ticks, may hold the value it had at any tick since the table was last flushed: the
// one it was last sent with. A row that appeared or went since then must be there or gone.
func (c *checker) requireEnd(player int, last cardinal.TickNum, held replicatest.State) {
	c.t.Helper()

	end, ok := c.tail[last]
	require.True(c.t, ok, "the replay did not reach tick %d", last)

	entry, ok := c.catalog.ByName("arena.Heading")
	require.True(c.t, ok)

	want := replicatest.State{
		Rows: make(map[replicatest.Key][]byte, len(end[player].Rows)), Singletons: end[player].Singletons,
	}

	for key, value := range end[player].Rows {
		want.Rows[key] = value

		if key.Type != entry.ID {
			continue
		}

		for tick := c.tailFrom; tick < last; tick++ {
			if earlier, had := c.tail[tick][player].Rows[key]; had && string(earlier) == string(held.Rows[key]) {
				want.Rows[key] = earlier
			}
		}
	}

	require.Empty(c.t, replicatest.Diff(c.catalog, want, held), "player %d at the end (tick %d)", player, last)
}

// copyJournal copies a journal directory, as it is, into a new directory and returns it. It is
// how a test keeps what a killed process left behind before the next process writes to it.
func copyJournal(tb testing.TB, dir string) string {
	tb.Helper()

	to := tb.TempDir()

	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err //nolint:wrapcheck // a test's helper
		}

		if d.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o700)
		}

		src, err := os.Open(path)
		if err != nil {
			return err //nolint:wrapcheck // a test's helper
		}

		defer src.Close()

		dst, err := os.OpenFile(filepath.Join(to, rel), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return err //nolint:wrapcheck // a test's helper
		}

		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Close()

			return err //nolint:wrapcheck // a test's helper
		}

		return dst.Close()
	})
	require.NoError(tb, err)

	return to
}
