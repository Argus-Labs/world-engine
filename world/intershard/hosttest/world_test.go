package hosttest_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
)

const (
	// testTickRate is fast, so that a test covers thousands of ticks in seconds.
	testTickRate = 400
	// testSnapshotEvery is short, so that a recovery starts from a snapshot and replays a log.
	testSnapshotEvery = 100
)

// -------------------------------------------------------------------------------------------------
// A shard in a process of its own
// -------------------------------------------------------------------------------------------------

// shard is one of the two shards, as its parent sees it: a journal directory, and the process
// that serves it now.
type shard struct {
	w    *testWorld
	game game
	dir  string
	// snapshotEvery is the journal's snapshot interval.
	snapshotEvery uint64
	// inProcess makes the shard's host run in the test's own process, and wrapStorage, for such a
	// shard, wraps its journal's storage.
	inProcess   bool
	wrapStorage func(journal.Storage) journal.Storage

	mu sync.Mutex
	// p is the process that serves the shard, or local the host in this process that does.
	p     *proc
	local *local
	// watch, when set, is shown every report of the shard.
	watch func(report)
	// lives counts the processes started on the directory.
	lives int
	// history is the journal's history, as the first process on the directory reported it.
	history string
	// rate is the posting rate the test last asked for, which every new process is told again.
	rate *Rate

	// The fields below are of the process that serves the shard now.

	// last is the newest report of the shard's state, and seen whether there is one.
	last report
	seen bool
	// url is where the process serves, once it says so, and management its management listener.
	url        string
	management string
	recovered  *report
	stalled    *report
	killed     *report
	closed     *report
}

func (s *shard) name() string { return s.game.name() }

// status returns the newest report of the shard's state.
func (s *shard) status() report {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.last
}

// serving reports whether the process has recovered its links and serves.
func (s *shard) serving() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.recovered != nil && s.url != ""
}

// onReport takes one report of the shard's process.
func (s *shard) onReport(r report) {
	s.mu.Lock()

	var problems []string

	switch r.Ev {
	case evViolation:
		problems = append(problems,
			fmt.Sprintf("the contract between host and link was broken at tick %d: %s", r.Tick, r.Msg))
	case evRecovered:
		s.recovered = &r
	case evStalled:
		s.stalled = &r
	case evKill:
		s.killed = &r
	case evClosed:
		s.closed = &r
	}

	if r.Ev != evViolation {
		s.last, s.seen = r, true
	}

	if r.History != "" {
		if s.history == "" {
			s.history = r.History
		} else if s.history != r.History {
			problems = append(problems,
				fmt.Sprintf("the journal's history was %s and a later process was given %s", s.history, r.History))
		}
	}

	watch := s.watch
	s.mu.Unlock()

	if watch != nil {
		watch(r)
	}

	// A message out of turn, a dead letter and a refused input are never right in these tests,
	// and the sooner one is reported the closer the report is to its cause.
	if bad := r.Ledger.bad(); bad > 0 {
		problems = append(problems, fmt.Sprintf("%d messages were applied out of turn: %+v", bad, r.Ledger.GotList))
	}

	if r.Ledger.Refused > 0 && !s.w.opts.refusals {
		problems = append(problems, fmt.Sprintf("the outbox limits refused %d posts", r.Ledger.Refused))
	}

	if r.Ledger.Probes.Bad > 0 {
		problems = append(problems, fmt.Sprintf("the probe's signals came out of turn: %+v", r.Ledger.Probes))
	}

	// An operator's drop is a dead letter, and only an operator makes one.
	if r.Link.DeadLetters > r.Link.Dropped || r.Link.RepliesNotOK > 0 || r.Link.Unroutable > 0 {
		problems = append(problems, fmt.Sprintf("the link dead-lettered or was refused: %+v", r.Link))
	}

	for _, problem := range problems {
		s.w.problemf("%s: %s", s.name(), problem)
	}
}

// servingLine is the part of a host's log line that a test reads.
type servingLine struct {
	Message    string `json:"message"`
	Address    string `json:"address"`
	Management string `json:"management_address"`
}

// onLine takes one line of the output of the shard's process.
func (s *shard) onLine(line string) {
	switch {
	case strings.Contains(line, "DATA RACE"):
		s.w.problemf("%s: the race detector found a race in the shard's process", s.name())
	case strings.HasPrefix(line, "panic:"), strings.HasPrefix(line, "fatal error:"):
		s.w.problemf("%s: the shard's process crashed: %s", s.name(), line)
	case strings.Contains(line, "the shard is serving"):
		var parsed servingLine
		if json.Unmarshal([]byte(line), &parsed) == nil && parsed.Address != "" {
			s.mu.Lock()
			s.url = "http://" + parsed.Address

			if parsed.Management != "" {
				s.management = "http://" + parsed.Management
			}

			s.mu.Unlock()
		}
	}
}

// -------------------------------------------------------------------------------------------------
// The world: a broker and two shards
// -------------------------------------------------------------------------------------------------

// worldOptions says how a test's shards are run.
type worldOptions struct {
	// duplicates is the duplicate window of the inbox streams. Zero means the link's default.
	duplicates time.Duration
	// rate is the tick rate of both shards. Zero means testTickRate.
	rate int
	// env is added to the environment of every shard's process, the replays' too.
	env []string
	// refusals is set when the test expects the outbox limits to refuse posts.
	refusals bool
}

// testWorld is what a scenario runs in: the broker, the two shards, and the test's own connection to
// the broker.
type testWorld struct {
	t    testing.TB
	opts worldOptions

	broker *broker
	js     jetstream.JetStream
	east   *shard
	west   *shard
	// crowd is the players, when the scenario has any.
	crowd *crowd

	mu       sync.Mutex
	problems []string
}

func newWorld(tb testing.TB, opts worldOptions) *testWorld {
	tb.Helper()

	w := &testWorld{t: tb, opts: opts}
	w.broker = startBroker(tb)
	w.broker.died = func(p *proc) {
		w.problemf("%s ended by itself: %s\n%s", p.name, p.describe(), p.logs.text())
	}

	conn, err := connect(w.broker.url(), "test")
	require.NoError(tb, err)
	tb.Cleanup(conn.Close)

	w.js, err = jetstream.New(conn)
	require.NoError(tb, err)

	w.east = &shard{w: w, game: game{life: 1}, dir: tb.TempDir(), snapshotEvery: testSnapshotEvery}
	w.west = &shard{w: w, game: game{west: true, life: 1}, dir: tb.TempDir(), snapshotEvery: testSnapshotEvery}

	return w
}

func (w *testWorld) shards() []*shard { return []*shard{w.east, w.west} }

// tickRate is the tick rate of both shards.
func (w *testWorld) tickRate() int {
	if w.opts.rate > 0 {
		return w.opts.rate
	}

	return testTickRate
}

// other returns the shard that s exchanges with.
func (w *testWorld) other(s *shard) *shard {
	if s == w.east {
		return w.west
	}

	return w.east
}

// problemf records something that must never happen. The next wait fails the test with it.
func (w *testWorld) problemf(format string, args ...any) {
	w.mu.Lock()
	w.problems = append(w.problems, fmt.Sprintf(format, args...))
	w.mu.Unlock()
}

// check fails the test if anything that must never happen has.
func (w *testWorld) check() {
	w.t.Helper()

	w.mu.Lock()
	problems := append([]string(nil), w.problems...)
	w.mu.Unlock()

	if len(problems) > 0 {
		require.FailNow(w.t, "the exchange went wrong", "%s\n%s", strings.Join(problems, "\n"), w.describe())
	}
}

// describe says where both shards stand.
func (w *testWorld) describe() string {
	var b strings.Builder

	for _, s := range w.shards() {
		r := s.status()

		fmt.Fprintf(&b, "%s (process %d): %s at tick %d, durable %d, outbox %d, rate %d-%d, ", s.name(), s.lives,
			r.Ev, r.Tick, r.Durable, r.Outbox, r.Ledger.Min, r.Ledger.Max)
		fmt.Fprintf(&b, "sent %+v, got %+v, link %+v\n", r.Ledger.Sent, r.Ledger.GotList, r.Link)
	}

	return b.String()
}

// await waits until cond holds. It fails the test when that takes longer than waitLimit, or as
// soon as something that must never happen has.
func (w *testWorld) await(what string, cond func() bool) {
	w.t.Helper()

	deadline := time.Now().Add(waitLimit())

	for {
		w.check()

		if cond() {
			return
		}

		if time.Now().After(deadline) {
			require.FailNow(w.t, "timed out", "waiting for: %s\n%s", what, w.describe())
		}

		// Polling: the children do the work this loop waits for.
		time.Sleep(2 * time.Millisecond)
	}
}

// env is the environment of a shard's process: what a deployment sets, and what the fixture reads.
func (w *testWorld) env(s *shard, kill string) []string {
	env := []string{
		envChild + "=" + childShard,
		envSide + "=" + s.name(),
		envLife + "=" + strconv.FormatUint(uint64(s.game.life), 10),
		envNATS + "=" + w.broker.url(),
		envKill + "=" + kill,
		"WORLD_PROJECT=" + projectName,
		"WORLD_SHARD_ID=" + s.name(),
		"WORLD_TICK_RATE=" + strconv.Itoa(w.tickRate()),
		// Never the defaults, which are fixed ports. The fixture sets the same in code.
		"WORLD_LISTEN=127.0.0.1:0",
		"WORLD_MANAGEMENT_LISTEN=127.0.0.1:0",
		"WORLD_JOURNAL_DIR=" + s.dir,
		"WORLD_SNAPSHOT_RATE=" + strconv.FormatUint(s.snapshotEvery, 10),
		// Every snapshot is kept, so that a replay covers the journal from its first tick.
		"WORLD_SNAPSHOT_KEEP=-1",
		"WORLD_AUTH_MODE=DEV",
		"OTEL_EXPORTER_OTLP_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=",
		"SENTRY_DSN=",
		"POSTHOG_API_KEY=",
		"LOG_FORMAT=json",
		"LOG_LEVEL=info",
	}

	if w.opts.duplicates > 0 {
		env = append(env, envDuplicates+"="+w.opts.duplicates.String())
	}

	env = append(env, w.opts.env...)

	if race := os.Getenv("GORACE"); race != "" {
		env = append(env, "GORACE="+race)
	}

	return env
}

// launch starts a process on the shard's journal directory and does not wait for it. kill arms a
// kill point from the start: "<point>:<nth>", or nothing.
func (w *testWorld) launch(s *shard, kill string) {
	w.t.Helper()

	s.mu.Lock()
	s.lives++
	s.seen, s.url, s.management = false, "", ""
	s.recovered, s.stalled, s.killed, s.closed = nil, nil, nil, nil
	rate := s.rate
	s.mu.Unlock()

	if s.inProcess {
		w.serveLocal(s, rate)

		return
	}

	p := spawn(w.t, fmt.Sprintf("%s#%d", s.name(), s.lives), w.env(s, kill), nil, procHooks{
		report: s.onReport,
		line:   s.onLine,
		doomed: kill != "",
		died: func(p *proc) {
			w.problemf("%s ended by itself: %s\n%s", p.name, p.describe(), p.logs.text())
		},
	})

	s.mu.Lock()
	s.p = p
	s.mu.Unlock()

	// The order is state once a tick has run it, and a process that lost that tick needs it again.
	if rate != nil {
		p.orderf("rate %d %d", rate.Min, rate.Max)
	}
}

// start starts a process on the shard's journal directory and waits until it serves.
func (w *testWorld) start(s *shard) {
	w.t.Helper()

	w.launch(s, "")
	w.await(s.name()+" to serve", s.serving)
}

// setRate orders the shard to post between low and high messages a tick, and waits until its
// state says so.
func (w *testWorld) setRate(s *shard, low, high uint32) {
	w.t.Helper()

	rate := Rate{Min: low, Max: high}

	s.mu.Lock()
	s.rate = &rate
	p, here := s.p, s.local
	s.mu.Unlock()

	if s.inProcess {
		here.fixture.setRate(rate)
	} else {
		p.orderf("rate %d %d", low, high)
	}

	w.await(fmt.Sprintf("%s to post %d to %d messages a tick", s.name(), low, high), func() bool {
		r := s.status()

		return r.Ev == evStatus && r.Ledger.Min == low && r.Ledger.Max == high
	})
}

// exchanging waits until both shards serve and each has applied more of the other's messages
// than it had when the wait began: whatever happened last, the exchange goes on both ways.
func (w *testWorld) exchanging() {
	w.t.Helper()

	for _, s := range w.shards() {
		w.await(s.name()+" to serve", s.serving)
	}

	const more = 5

	from := []uint64{w.east.status().Ledger.applied(), w.west.status().Ledger.applied()}

	w.await("both shards to apply more of each other's messages", func() bool {
		return w.east.status().Ledger.applied() >= from[0]+more && w.west.status().Ledger.applied() >= from[1]+more
	})
}

// murder kills the shard's process from outside.
func (w *testWorld) murder(s *shard) {
	w.t.Helper()

	s.p.kill()
}

// suicide arms a kill point in the shard's process and waits for the process to die at it. It
// returns what the process reported as it died.
func (w *testWorld) suicide(s *shard, point string, nth int) report {
	w.t.Helper()

	s.p.expected.Store(true)
	s.p.orderf("kill %s %d", point, nth)

	return w.died(s, point)
}

// died waits for the shard's process to die at the kill point it was armed with.
func (w *testWorld) died(s *shard, point string) report {
	w.t.Helper()

	w.await(fmt.Sprintf("%s to die at %q", s.name(), point), s.p.gone)
	s.p.requireKilled()

	s.mu.Lock()
	killed := s.killed
	s.mu.Unlock()

	require.NotNil(w.t, killed, "%s died without reaching %q\n%s", s.name(), point, s.p.logs.text())
	require.Equal(w.t, point, killed.Point)

	return *killed
}

// stop stops the shard's process cleanly and returns its last report.
func (w *testWorld) stop(s *shard) report {
	w.t.Helper()

	if s.inProcess {
		require.NoError(w.t, s.local.stop(), "%s: a shard told to stop stops cleanly", s.name())
	} else {
		s.p.expected.Store(true)

		require.NoError(w.t, s.p.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(w.t, s.p.wait(), "%s: a shard told to stop exits with status 0\n%s", s.name(), s.p.logs.text())
	}

	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()

	require.NotNil(w.t, closed, "%s stopped without closing its links", s.name())
	require.Equal(w.t, closed.Tick, closed.Durable,
		"%s: the links were closed before the last tick was durable", s.name())
	require.Equal(w.t, uint64(1), closed.Calls.Recovered, "%s: the link was recovered once", s.name())
	require.Equal(w.t, uint64(1), closed.Calls.Close, "%s: the link was closed once", s.name())
	require.Equal(w.t, closed.Calls.Admit, closed.Calls.Committed, "%s: every Admit had its Committed", s.name())

	w.check()

	return *closed
}

// wipe removes the journal of a shard whose process has gone: its log, its snapshots and, unless
// it is kept, the host's own file beside them. The process that follows starts a journal from
// nothing, which is another life of the shard.
func (w *testWorld) wipe(s *shard, keepMeta bool) {
	w.t.Helper()

	entries, err := os.ReadDir(s.dir)
	require.NoError(w.t, err)

	for _, entry := range entries {
		if keepMeta && entry.Name() == "host.json" {
			continue
		}

		require.NoError(w.t, os.RemoveAll(filepath.Join(s.dir, entry.Name())))
	}

	s.mu.Lock()
	s.game.life++
	s.history = ""
	s.mu.Unlock()
}

// replay replays the shard's journal in a process of its own, from its first tick to its last,
// and returns the line the replay ends with.
func (w *testWorld) replay(s *shard) string {
	w.t.Helper()

	p := spawn(w.t, s.name()+"-replay", w.env(s, ""), []string{"replay", "--journal", s.dir}, procHooks{doomed: true})

	require.NoError(w.t, p.wait(), "%s: the replay of the journal failed\n%s", s.name(), p.logs.text())
	require.True(w.t, p.logs.contains("replay ok"), "%s", p.logs.text())

	text := p.logs.text()

	return text[strings.LastIndex(text, "replay ok"):]
}

// -------------------------------------------------------------------------------------------------
// The broker's streams
// -------------------------------------------------------------------------------------------------

func inboxStream(addr world.Address) string {
	return "ISC_" + strings.ReplaceAll(string(addr), ".", "_")
}

func deadStream(addr world.Address) string {
	return "ISC_DEAD_" + strings.ReplaceAll(string(addr), ".", "_")
}

// stream returns the state of a stream, or false while it cannot be read.
func (w *testWorld) stream(name string) (jetstream.StreamState, bool) {
	ctx, cancel := context.WithTimeout(w.t.Context(), 5*time.Second)
	defer cancel()

	stream, err := w.js.Stream(ctx, name)
	if err != nil {
		return jetstream.StreamState{}, false
	}

	info, err := stream.Info(ctx)
	if err != nil {
		return jetstream.StreamState{}, false
	}

	return info.State, true
}

// streamsEmpty reports whether both inboxes hold nothing: every message the broker accepted has
// been acknowledged by the shard it was for.
func (w *testWorld) streamsEmpty() bool {
	for _, s := range w.shards() {
		if state, ok := w.stream(inboxStream(s.game.address())); !ok || state.Msgs != 0 {
			return false
		}
	}

	return true
}

// -------------------------------------------------------------------------------------------------
// The end of a scenario
// -------------------------------------------------------------------------------------------------

// outcome is where a scenario left the two shards.
type outcome struct {
	east report
	west report
}

// matched reports whether everything from posted to to was applied by it, exactly as posted and
// in order, and nothing is left on the way out.
func matched(from, to *shard) bool {
	sent, got := from.status(), to.status()

	return sent.Ev == evStatus && got.Ev == evStatus &&
		sent.Ledger.Sent == got.Ledger.got(from.game.address(), from.game.life) &&
		sent.Outbox == 0 && sent.Link.OutboxDepth == 0
}

// finish ends a scenario and checks what every scenario must leave behind: each message of a
// tick that survived was applied exactly once, in the order its sender posted it; both outboxes
// are empty; both inboxes are empty at the broker; no message was ever dead-lettered; both
// processes stop cleanly; the journals give back the same state to the next processes; and both
// journals replay.
func (w *testWorld) finish() outcome {
	w.t.Helper()

	// Nobody posts any more: the players leave, and the game is told to stop.
	if w.crowd != nil {
		w.crowd.leave()
	}

	for _, s := range w.shards() {
		w.setRate(s, 0, 0)
	}

	w.await("everything posted to be applied, and the outboxes and the inboxes to be empty", func() bool {
		return matched(w.east, w.west) && matched(w.west, w.east) && w.streamsEmpty()
	})

	before := []report{w.east.status(), w.west.status()}

	for _, s := range w.shards() {
		r := s.status()

		require.Zero(w.t, r.Ledger.bad(), "%s applied messages out of turn", s.name())
		require.Zero(w.t, r.Outbox, "%s: the outbox holds messages", s.name())

		// Nothing was ever published to a dead-letter stream, by any process of the scenario.
		dead, ok := w.stream(deadStream(s.game.address()))
		require.True(w.t, ok, "%s has no dead-letter stream", s.name())
		require.Zero(w.t, dead.Msgs, "%s has dead letters", s.name())
		require.Zero(w.t, dead.LastSeq, "%s had dead letters", s.name())
	}

	// A clean stop, and what it leaves. The reports of the stop are the outcome: a status report
	// is of one tick, and the link's counters may have moved since.
	var out outcome

	for i, s := range w.shards() {
		closed := w.stop(s)

		require.Equal(w.t, before[i].Ledger.Sent, closed.Ledger.Sent, s.name())
		require.Equal(w.t, before[i].Ledger.GotList, closed.Ledger.GotList, s.name())

		*[]*report{&out.east, &out.west}[i] = closed
	}

	require.True(w.t, w.streamsEmpty(), "a clean stop left messages in an inbox")

	// The journals' own account: what the next processes recover is what the last ones had.
	for _, s := range w.shards() {
		w.launch(s, "")
	}

	for i, s := range w.shards() {
		w.await(s.name()+" to serve again", s.serving)

		s.mu.Lock()
		recovered := *s.recovered
		s.mu.Unlock()

		want := []report{out.east, out.west}[i]

		require.Equal(w.t, want.Ledger, recovered.Ledger, "%s: the journal gave back another ledger", s.name())
		require.Zero(w.t, recovered.Outbox, "%s: the journal holds messages in the outbox", s.name())
		require.Zero(w.t, recovered.Link.Posted, "%s: the link found messages to publish", s.name())
	}

	for _, s := range w.shards() {
		w.stop(s)
	}

	require.True(w.t, w.streamsEmpty(), "the last start left messages in an inbox")

	for _, s := range w.shards() {
		w.t.Logf("%s: %s", s.name(), w.replay(s))
	}

	w.check()

	return out
}
