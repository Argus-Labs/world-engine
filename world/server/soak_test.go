package server_test

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/replica"
	"github.com/argus-labs/world-engine/world/replica/replicatest"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"
)

const (
	// soakEnv sets how long TestSoak runs, as a Go duration: "10m", "1h". Unset, the test runs for
	// soakDefault, which shows that it works and little else.
	soakEnv     = "WORLD_SOAK_DURATION"
	soakDefault = 3 * time.Second
	// soakProfilesEnv names a directory. Set, the test writes the goroutine and heap profiles of
	// the last sample of the first tenth of the run and of the last sample there, for whoever has
	// to find what grew.
	soakProfilesEnv = "WORLD_SOAK_PROFILES"
	// soakLong is the duration from which the heap is held to the strict bound: a shorter run
	// ends before the process's caches have filled.
	soakLong = time.Minute

	// soakSteady players keep one session for the whole soak, and soakChurners clients come and
	// go around them.
	soakSteady   = 4
	soakChurners = 8
	// soakWait is how long a client waits for something the shard owes it.
	soakWait = time.Minute
)

// roundKind is what a churning client does with one visit.
type roundKind int

const (
	// roundPlain opens a session, sends commands, has them answered, and leaves.
	roundPlain roundKind = iota
	// roundSupersede opens a second session while the first is open, and finishes on it.
	roundSupersede
	// roundSever has its connection cut under its session, comes back, and finishes.
	roundSever
	// roundFresh is a plain round by an identity the shard has never seen.
	roundFresh
	// roundLag stops reading until the shard ends the session as lagged.
	roundLag

	roundKinds
)

func (k roundKind) String() string {
	return [...]string{"plain", "supersede", "sever", "fresh", "lag"}[k]
}

// soakSample is the process at one quiet moment of the soak: no client has anything in flight, the
// shard has its steady sessions and no other, and the garbage has been collected.
type soakSample struct {
	at         time.Duration
	tick       world.TickNum
	goroutines int
	heap       uint64
	objects    uint64
	sessions   uint64
	commands   uint64
}

// soak is a soak test in progress.
type soak struct {
	t       *testing.T
	r       *running
	ref     *reference
	catalog *wire.Catalog

	// gate is held for reading by a client for as long as it has anything in flight, and for
	// writing by the sampler.
	gate sync.RWMutex
	stop chan struct{}
	once sync.Once
	// failed is set when a client found something wrong, and ends the soak early.
	failed atomic.Bool
	// lagEvery is how often the first churner makes a visit that lags.
	lagEvery time.Duration

	fresh      atomic.Int64
	rounds     [roundKinds]atomic.Int64
	unexpected atomic.Int64
	// counts holds, for each churner, the last sequence number its own identity has used. A
	// command's number is its identity's, whatever session carries it, so a churner that comes
	// back as the identity it was goes on counting where it stopped. unread holds the last number
	// it used on a visit that lagged, whose replies it did not read: one of those may still come
	// on a later visit. Only the churner touches its entries.
	counts [soakChurners]uint64
	unread [soakChurners]uint64

	// players are the steady players, and streams the session each has now. A player's stream is
	// its own while it holds the gate for reading, and the sampler's while that holds it.
	players []*player
	streams []*stream
}

func (s *soak) fail(err error) {
	s.once.Do(func() {
		s.t.Errorf("soak: %v", err)
		s.failed.Store(true)
		close(s.stop)
	})
}

func (s *soak) stopped() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// await polls cond until it holds, and reports whether it did in time.
func await(cond func() bool, within time.Duration) bool {
	deadline := time.Now().Add(within)

	for !cond() {
		if time.Now().After(deadline) {
			return false
		}

		time.Sleep(500 * time.Microsecond)
	}

	return true
}

// session opens a session for p and waits for its first frames.
func (s *soak) session(p *player, mirror *replica.Mirror) (*stream, error) {
	var (
		l   *stream
		err error
	)

	// A shard under load may end a session before it has begun; the client tries again.
	for attempt := 0; ; attempt++ {
		if l, err = p.open(mirror); err != nil {
			return nil, fmt.Errorf("open a session: %w", err)
		}

		if await(func() bool { return l.live() || !l.open() }, soakWait) && l.open() {
			return l, nil
		}

		ended := !l.open()

		l.close()

		if !ended || attempt == 3 {
			return nil, fmt.Errorf("player %d: a session got no frames", p.index)
		}

		s.unexpected.Add(1)
	}
}

// finish waits until every command of p has its reply. A session the shard ended on the way, as
// a shard under load may, is replaced, and the commands without a reply go out again.
func (s *soak) finish(p *player, l *stream) (*stream, error) {
	deadline := time.Now().Add(soakWait)

	for p.unanswered() > 0 {
		if !l.open() {
			s.unexpected.Add(1)

			next, err := s.session(p, l.mirror)
			if err != nil {
				return l, err
			}

			l = next

			p.resend(l)
		}

		if time.Now().After(deadline) {
			return l, fmt.Errorf("player %d: %d commands were never answered", p.index, p.unanswered())
		}

		time.Sleep(500 * time.Microsecond)
	}

	return l, nil
}

// churn is one churning client: visit after visit until the soak stops, the four ordinary kinds
// in turn. The first churner also lags, once at the start and then every lagEvery: a visit that
// lags takes seconds, most of them the lag limit.
func (s *soak) churn(worker int) {
	var lagged time.Time

	for n := 0; !s.stopped(); n++ {
		kind := roundKind((worker + n) % int(roundLag))

		if worker == 0 && time.Since(lagged) >= s.lagEvery {
			kind, lagged = roundLag, time.Now()
		}

		s.gate.RLock()
		err := s.round(worker, kind)
		s.gate.RUnlock()

		if err != nil {
			s.fail(fmt.Errorf("churner %d, a %s visit: %w", worker, kind, err))

			return
		}

		s.rounds[kind].Add(1)
	}
}

// round is one visit of a churning client. Whatever it opened is closed when it returns.
func (s *soak) round(worker int, kind roundKind) error {
	// A churner has an identity of its own, which has no hero: it hits one of the steady players'.
	identity := soakSteady + worker
	if kind == roundFresh {
		identity = 1_000_000 + int(s.fresh.Add(1))
	}

	p := newPlayer(s.t, identity, s.r.url, s.catalog)
	p.hero = worker % soakSteady

	defer p.closeIdle()

	if kind != roundFresh {
		p.seq, p.settled, p.unread = s.counts[worker], s.counts[worker], s.unread[worker]

		defer func() {
			s.counts[worker] = p.seq

			if kind == roundLag {
				s.unread[worker] = p.seq
			}
		}()
	}

	if kind == roundLag {
		return s.lag(p)
	}

	l, err := s.session(p, nil)
	if err != nil {
		return err
	}

	defer func() { l.close() }()

	for range 4 {
		p.hit(l)
	}

	switch kind {
	case roundSupersede:
		// A second device: the shard ends the first session when the second opens.
		second, err := s.session(p, nil)
		if err != nil {
			return err
		}

		if !l.endsWithin(soakWait) {
			second.close()

			return fmt.Errorf("player %d: a superseded session was not ended", p.index)
		}

		l = second

		p.resend(l)
	case roundSever:
		// The network goes away under the session, and the client comes back on a new connection
		// with the mirror it had.
		p.sever()

		if !l.endsWithin(soakWait) {
			return fmt.Errorf("player %d: a severed session did not end", p.index)
		}

		if l, err = s.session(p, l.mirror); err != nil {
			return err
		}

		p.resend(l)
	case roundPlain, roundFresh, roundLag, roundKinds:
	}

	for range 4 {
		p.hit(l)
	}

	if l, err = s.finish(p, l); err != nil {
		return err
	}

	return p.settle()
}

// lag is a visit that stops reading: the shard queues frames for it until the oldest is past the
// lag limit, and ends the session. The client goes on sending all the while, so that its frames
// are not empty and its window fills, whatever the other clients are doing. None of those commands
// is checked for a reply: the client is not reading.
func (s *soak) lag(p *player) error {
	p.window = 64 << 10

	l, err := s.session(p, nil)
	if err != nil {
		return err
	}

	before := s.r.host.SessionStats()

	l.hold.Lock()
	// The count may be another session's: a shard under load may find any client lagging. Either
	// way the visit is over. So it is if the shard ends the session for sending too much: this
	// client sends faster than its rate limit allows, and is answered THROTTLED for every command
	// over it.
	await(func() bool {
		for range 8 {
			p.hit(l)
		}

		now := s.r.host.SessionStats()

		return now.Lagged > before.Lagged || now.Flooded > before.Flooded || s.stopped()
	}, 10*time.Second)
	l.hold.Unlock()

	l.close()

	return nil
}

// steady is one of the players that stay: it hits its hero, a few commands at a time, for as long
// as the soak runs, on one session unless the shard ends it.
func (s *soak) steady(index int) {
	p := s.players[index]

	for !s.stopped() {
		s.gate.RLock()

		for range 4 {
			p.hit(s.streams[index])
		}

		next, err := s.finish(p, s.streams[index])
		s.streams[index] = next

		s.gate.RUnlock()

		if err != nil {
			s.fail(err)

			return
		}

		time.Sleep(2 * time.Millisecond)
	}
}

// connected sees to it that every steady player has an open session, which a shard under load may
// have ended while the player was waiting at the gate, and reports whether the shard has the
// steady sessions and no other. The caller holds the gate.
func (s *soak) connected() (bool, error) {
	for i, l := range s.streams {
		if l.open() {
			continue
		}

		s.unexpected.Add(1)

		next, err := s.session(s.players[i], l.mirror)
		if err != nil {
			return false, err
		}

		s.streams[i] = next
	}

	stats := s.r.host.SessionStats()

	return stats.Opened-stats.Closed == soakSteady, nil
}

// quietGoroutines waits for the goroutines of the clients that left to end, and returns how many
// are running: at most floor, when that many is known to be possible, or a count that has stopped
// changing.
func quietGoroutines(floor int) int {
	deadline := time.Now().Add(5 * time.Second)
	last, same := runtime.NumGoroutine(), 0

	for time.Now().Before(deadline) {
		n := runtime.NumGoroutine()
		if floor > 0 && n <= floor {
			return n
		}

		if n == last {
			same++
		} else {
			last, same = n, 0
		}

		if floor == 0 && same >= 50 {
			return n
		}

		time.Sleep(10 * time.Millisecond)
	}

	return runtime.NumGoroutine()
}

// writeProfiles writes the process's goroutine and heap profiles to dir, under names that end in
// label.
func writeProfiles(dir, label string) error {
	for _, profile := range []struct {
		name  string
		debug int
		ext   string
	}{{"goroutine", 1, "txt"}, {"heap", 0, "pb.gz"}} {
		file, err := os.Create(filepath.Join(dir, fmt.Sprintf("%s-%s.%s", profile.name, label, profile.ext)))
		if err != nil {
			return fmt.Errorf("write a profile: %w", err)
		}

		err = pprof.Lookup(profile.name).WriteTo(file, profile.debug)

		if closeErr := file.Close(); err == nil {
			err = closeErr
		}

		if err != nil {
			return fmt.Errorf("write a profile: %w", err)
		}
	}

	return nil
}

// sample takes a sample: it waits for every client to have nothing in flight, holds them there,
// and measures. With a label it also writes the process's profiles.
func (s *soak) sample(
	start time.Time, floor int, reader *sdkmetric.ManualReader, label string,
) (soakSample, error) {
	s.gate.Lock()
	defer s.gate.Unlock()

	// Every command the steady players have sent was answered once. They forget them here, so
	// that what the test itself remembers does not grow with the soak.
	for _, p := range s.players {
		if err := p.settle(); err != nil {
			return soakSample{}, err
		}

		// Retained map capacity in a load generator would otherwise
		// count as server heap, even after the replies have been cleared.
		p.mu.Lock()
		p.replies = make(map[uint64]int)
		p.told = make(map[uint64]world.TickNum)
		p.mu.Unlock()
	}

	// The shard has the steady sessions and no other.
	var failed error

	quiet := await(func() bool {
		only, err := s.connected()
		failed = err

		return only || err != nil
	}, soakWait)

	switch {
	case failed != nil:
		return soakSample{}, failed
	case !quiet:
		stats := s.r.host.SessionStats()

		return soakSample{}, fmt.Errorf("the shard has %d sessions with %d players connected",
			stats.Opened-stats.Closed, soakSteady)
	}

	// An exporter collects the metrics now and then; so does the soak.
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		return soakSample{}, fmt.Errorf("collect the metrics: %w", err)
	}

	goroutines := quietGoroutines(floor)

	runtime.GC()
	runtime.GC()

	var mem runtime.MemStats

	runtime.ReadMemStats(&mem)

	if dir := os.Getenv(soakProfilesEnv); dir != "" && label != "" {
		if err := writeProfiles(dir, label); err != nil {
			return soakSample{}, err
		}
	}

	stats := s.r.host.SessionStats()

	return soakSample{
		at: time.Since(start), tick: s.ref.tick(), goroutines: goroutines,
		heap: mem.HeapAlloc, objects: mem.HeapObjects,
		sessions: stats.Opened, commands: stats.Admitted,
	}, nil
}

// dirSize returns the size of the files under dir.
func dirSize(dir string) int64 {
	total := int64(0)

	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil //nolint:nilerr // a file the journal removed meanwhile is not counted
		}

		if info, err := entry.Info(); err == nil {
			total += info.Size()
		}

		return nil
	})

	return total
}

// TestSoak runs a shard with clients that come and go, for the duration WORLD_SOAK_DURATION
// gives, and checks that the process does not grow: the number of goroutines and the heap after a
// collection are the same in the last tenth of the run as in the first.
//
// Four players keep a session and play for the whole run. Eight clients churn around them: each
// visit opens a session, sends commands and has every one answered exactly once, and on the way is
// replaced by a second session of its identity, or has its connection cut and comes back, or
// arrives as an identity the shard has never seen. Now and then one of them stops reading, and
// sends faster than its rate limit, until it is dropped as lagged.
// Each sample is taken with the churners between two visits, so that it measures what the shard
// keeps and not what is passing through.
//
// The clients run in the test's process, so the numbers are the shard's and its clients' together.
// The test is not parallel: goroutines and heap are the process's, and another test's would be
// counted.
//
//	WORLD_SOAK_DURATION=10m go test ./world/server -run '^TestSoak$' -v -timeout 20m
func TestSoak(t *testing.T) {
	duration := soakDefault

	if text := os.Getenv(soakEnv); text != "" {
		parsed, err := time.ParseDuration(text)
		require.NoError(t, err, "%s is not a duration", soakEnv)

		duration = parsed
	}

	// A short run takes ten samples and has one visit that lags. A long one takes fifty, and has
	// a visit lag every twenty seconds.
	samples, lagEvery := 10, 24*time.Hour
	if duration >= soakLong {
		samples, lagEvery = 50, 20*time.Second
	}

	base := runtime.NumGoroutine()

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	mods := game(soakSteady, session.Module())
	ref := &reference{players: soakSteady}
	dir := t.TempDir()

	opts := options(t, dir, mods)
	opts.Links = []server.Link{ref}
	opts.MeterProvider = meters
	// What the shard logs about a client that lagged is not kept: over an hour it would be the
	// test's own growth.
	opts.Log = zerolog.Nop()
	opts.SnapshotEvery = testTickRate
	opts.Sessions.LagLimit = time.Second
	opts.Sessions.TeardownGrace = 200 * time.Millisecond
	opts.Sessions.CommandRate = 5000
	opts.Sessions.CommandBurst = 5000
	// An identity that left is forgotten well within the first tenth of the run, so that the
	// identities the shard remembers are as many at the end as at the start.
	opts.Sessions.Retention = 2 * time.Second

	r := boot(t, opts, mods)
	ref.catalog = r.host.Catalog()
	r.start()

	s := &soak{
		t: t, r: r, ref: ref, catalog: r.host.Catalog(), stop: make(chan struct{}), lagEvery: lagEvery,
		players: make([]*player, soakSteady), streams: make([]*stream, soakSteady),
	}

	for i := range s.players {
		s.players[i] = newPlayer(t, i, r.url, s.catalog)

		l, err := s.session(s.players[i], nil)
		require.NoError(t, err)

		s.streams[i] = l
	}

	var clients sync.WaitGroup

	// The floor of the goroutine count is the shard with its steady sessions and every client
	// waiting at the gate, which is what each sample waits to see again. It is taken once, before
	// any churner has made a visit. A sample that had to find it, by waiting for the count to stop
	// moving, held the clients long enough for the shard to forget the identities that had left,
	// and read its heap low.
	s.gate.Lock()

	for i := range s.players {
		clients.Go(func() { s.steady(i) })
	}

	for worker := range soakChurners {
		clients.Go(func() { s.churn(worker) })
	}

	floor := quietGoroutines(0)

	s.gate.Unlock()
	t.Logf("soak: %d goroutines with the steady sessions open and the clients waiting", floor)

	// The samples: one after every stretch of churning. Taking one waits for the visits in
	// progress, so the run lasts somewhat longer than the duration asked for.
	start := time.Now()
	series := make([]soakSample, 0, samples)

	for k := 1; k <= samples && !s.failed.Load(); k++ {
		time.Sleep(duration / time.Duration(samples))

		label := ""

		switch k {
		case samples / 10:
			label = "first"
		case samples:
			label = "last"
		}

		sample, err := s.sample(start, floor, reader, label)
		if err != nil {
			s.fail(err)

			break
		}

		floor = min(floor, sample.goroutines)

		series = append(series, sample)

		t.Logf("soak %8.1fs  tick %8d  goroutines %4d  heap %8.3f MiB  objects %8d  sessions %8d  commands %9d",
			sample.at.Seconds(), sample.tick, sample.goroutines, float64(sample.heap)/(1<<20), sample.objects,
			sample.sessions, sample.commands)
	}

	s.once.Do(func() { close(s.stop) })
	clients.Wait()

	require.False(t, s.failed.Load(), "the soak failed")
	require.Len(t, series, samples)

	// The run ends as any other: the steady players' mirrors hold what the shard holds.
	for _, p := range s.players {
		require.NoError(t, p.settle())
	}

	journalBytes := dirSize(dir)
	stats := r.host.SessionStats()

	require.NoError(t, r.stop())

	for i, l := range s.streams {
		require.True(t, l.endsWithin(soakWait), "player %d's stream outlived the shard", i)
		require.Equal(t, ref.tick(), l.tick(), "player %d did not get the last tick", i)
		require.Empty(t, replicatest.Diff(s.catalog, ref.final[i], l.held()), "player %d at the end", i)

		s.players[i].closeIdle()
	}

	require.NoError(t, meters.Shutdown(context.Background()))
	requireNoGoroutineLeak(t, base)

	// Flat: the last tenth of the run against the first.
	tenth := samples / 10
	first, last := series[:tenth], series[samples-tenth:]

	goroutines := func(of []soakSample) int {
		most := 0
		for _, sample := range of {
			most = max(most, sample.goroutines)
		}

		return most
	}
	heap := func(of []soakSample) float64 {
		sum := 0.0
		for _, sample := range of {
			sum += float64(sample.heap)
		}

		return sum / float64(len(of))
	}

	// A long run's heap may end a tenth above where it began, and a megabyte: what a collection
	// leaves varies by about that. A short run is held to less, since its first sample is taken
	// before the process has warmed up.
	ratio, slack := 1.10, float64(1<<20)
	if duration < soakLong {
		ratio, slack = 1.5, float64(16<<20)
	}

	firstHeap, lastHeap := heap(first), heap(last)

	var rounds []string
	for kind := range roundKinds {
		rounds = append(rounds, fmt.Sprintf("%d %s", s.rounds[kind].Load(), kind))
	}

	t.Logf("soak of %s: %d ticks; visits: %s; %d sessions (%d superseded, %d lagged, %d ended unexpectedly); "+
		"%d commands run, %d repeats of which %d were answered again; journal %0.1f MiB on disk",
		duration, ref.tick(), strings.Join(rounds, ", "), stats.Opened, stats.Superseded, stats.Lagged,
		s.unexpected.Load(), stats.Admitted, stats.Duplicate, stats.Replayed, float64(journalBytes)/(1<<20))
	t.Logf("first tenth: %d goroutines, heap %.3f MiB; last tenth: %d goroutines, heap %.3f MiB (%+.1f%%)",
		goroutines(first), firstHeap/(1<<20), goroutines(last), lastHeap/(1<<20), 100*(lastHeap-firstHeap)/firstHeap)

	// No client reused a number or fell out of the shard's window: every command either ran or was
	// a repeat of one that had.
	assert.Zero(t, stats.Stale, "commands dropped as older than the dedupe window")

	assert.LessOrEqual(t, goroutines(last), goroutines(first),
		"goroutines: more in the last tenth of the run than in the first")
	assert.LessOrEqual(t, lastHeap, firstHeap*ratio+slack,
		"heap after a collection: %.3f MiB in the first tenth of the run, %.3f MiB in the last",
		firstHeap/(1<<20), lastHeap/(1<<20))
}
