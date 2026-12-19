package server_test

import (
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
	"github.com/argus-labs/world-engine/world/server"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/sync/synctest"
	"github.com/argus-labs/world-engine/world/wire"
)

const (
	soakEnv         = "WORLD_SOAK_DURATION"
	soakDefault     = 3 * time.Second
	soakProfilesEnv = "WORLD_SOAK_PROFILES"
	soakLong        = time.Minute

	soakSteady   = 4
	soakChurners = 8
	soakWait     = time.Minute
)

type roundKind int

const (
	roundPlain roundKind = iota
	roundSupersede
	roundSever
	roundFresh
	roundLag

	roundKinds
)

func (k roundKind) String() string {
	return [...]string{"plain", "supersede", "sever", "fresh", "lag"}[k]
}

type soakSample struct {
	at         time.Duration
	tick       world.TickNum
	goroutines int
	heap       uint64
	objects    uint64
	sessions   uint64
	commands   uint64
}

type soak struct {
	t       *testing.T
	r       *running
	ref     *reference
	catalog *wire.Catalog

	gate     sync.RWMutex
	stop     chan struct{}
	once     sync.Once
	failed   atomic.Bool
	lagEvery time.Duration

	fresh      atomic.Int64
	rounds     [roundKinds]atomic.Int64
	unexpected atomic.Int64
	counts     [soakChurners]uint64
	unread     [soakChurners]uint64

	players []*player
	streams []*stream
}

func (s *soak) fail(err error) {
	s.t.Helper()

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

func (s *soak) session(p *player, mirror *worldsync.Mirror) (*stream, error) {
	var (
		l   *stream
		err error
	)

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

func (s *soak) round(worker int, kind roundKind) error {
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

func (s *soak) lag(p *player) error {
	p.window = 64 << 10

	l, err := s.session(p, nil)
	if err != nil {
		return err
	}

	before := s.r.host.SessionStats()

	l.hold.Lock()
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

func (s *soak) sample(
	start time.Time, floor int, reader *sdkmetric.ManualReader, label string,
) (soakSample, error) {
	s.gate.Lock()
	defer s.gate.Unlock()

	for _, p := range s.players {
		if err := p.settle(); err != nil {
			return soakSample{}, err
		}

		p.mu.Lock()
		p.replies = make(map[uint64]int)
		p.told = make(map[uint64]world.TickNum)
		p.mu.Unlock()
	}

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

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(s.t.Context(), &collected); err != nil {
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

func dirSize(dir string) int64 {
	total := int64(0)

	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil //nolint:nilerr // a file removed concurrently is not counted
		}

		if info, err := entry.Info(); err == nil {
			total += info.Size()
		}

		return nil
	})

	return total
}

// TestSoak runs a shard with steady and churning clients for WORLD_SOAK_DURATION and verifies
// goroutine and heap counts remain bounded.
func TestSoak(t *testing.T) {
	duration := soakDefault

	if text := os.Getenv(soakEnv); text != "" {
		parsed, err := time.ParseDuration(text)
		require.NoError(t, err, "%s is not a duration", soakEnv)

		duration = parsed
	}

	samples, lagEvery := 10, 24*time.Hour
	if duration >= soakLong {
		samples, lagEvery = 50, 20*time.Second
	}

	base := runtime.NumGoroutine()

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	factory := game(soakSteady, withSignals)
	ref := &reference{players: soakSteady}
	dir := t.TempDir()

	opts := options(t, dir, factory)
	opts.Links = []server.Link{ref}
	opts.MeterProvider = meters
	opts.Log = zerolog.Nop()
	opts.SnapshotRate = testTickRate
	opts.Sessions.LagLimit = time.Second
	opts.Sessions.TeardownGrace = 200 * time.Millisecond
	opts.Sessions.CommandRate = 5000
	opts.Sessions.CommandBurst = 5000
	opts.Sessions.Retention = 2 * time.Second

	r := boot(t, opts, factory)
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

	for _, p := range s.players {
		require.NoError(t, p.settle())
	}

	snapBytes := dirSize(dir)
	stats := r.host.SessionStats()

	require.NoError(t, r.stop())

	for i, l := range s.streams {
		require.True(t, l.endsWithin(soakWait), "player %d's stream outlived the shard", i)
		require.Equal(t, ref.tick(), l.tick(), "player %d did not get the last tick", i)
		require.Empty(t, synctest.Diff(s.catalog, ref.final[i], l.held()), "player %d at the end", i)

		s.players[i].closeIdle()
	}

	require.NoError(t, meters.Shutdown(t.Context()))
	requireNoGoroutineLeak(t, base)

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
		"%d commands run, %d repeats of which %d were answered again; snapshots %0.1f MiB on disk",
		duration, ref.tick(), strings.Join(rounds, ", "), stats.Opened, stats.Superseded, stats.Lagged,
		s.unexpected.Load(), stats.Admitted, stats.Duplicate, stats.Replayed, float64(snapBytes)/(1<<20))
	t.Logf("first tenth: %d goroutines, heap %.3f MiB; last tenth: %d goroutines, heap %.3f MiB (%+.1f%%)",
		goroutines(first), firstHeap/(1<<20), goroutines(last), lastHeap/(1<<20), 100*(lastHeap-firstHeap)/firstHeap)

	assert.Zero(t, stats.Stale, "commands dropped as older than the dedupe window")

	assert.LessOrEqual(t, goroutines(last), goroutines(first),
		"goroutines: more in the last tenth of the run than in the first")
	assert.LessOrEqual(t, lastHeap, firstHeap*ratio+slack,
		"heap after a collection: %.3f MiB in the first tenth of the run, %.3f MiB in the last",
		firstHeap/(1<<20), lastHeap/(1<<20))
}
