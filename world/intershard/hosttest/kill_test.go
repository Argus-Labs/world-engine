package hosttest_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The kills that are not a point in the shard's own code.
const (
	// pointRandom: the parent kills the process at a time the seed picks.
	pointRandom = "random"
	// pointBoot: the parent kills the process, starts another and kills that one while it starts.
	pointBoot = "boot"

	victimBoth = "both"
)

// windowOf names the crash window of intershard/DESIGN.md that a kill point lies in.
func windowOf(point string) string {
	switch point {
	case pointPosted, pointPostedDurable, pointLostPosted:
		return "W1 sender, before the publish"
	case pointPublished, pointAcked:
		return "W2 sender, after the publish"
	case pointApplied, pointLostApplied:
		return "W3 receiver, before the applying tick is durable"
	case pointAppliedDurable:
		return "W4 receiver, durable and not acknowledged"
	case pointRecovered, pointBoot:
		return "during the restart"
	default:
		return "at a time the seed picked"
	}
}

// ownPoints are the kill points in the shard's own code that a running process can be armed with.
func ownPoints() []string {
	return []string{
		pointPosted, pointPostedDurable, pointLostPosted, pointPublished, pointAcked,
		pointApplied, pointLostApplied, pointAppliedDurable,
	}
}

// bothPoints are the points at which the first of two shards is killed when both are: a time the
// seed picks, or a point of its own code.
func bothPoints() []string {
	return []string{pointRandom, pointPublished, pointApplied, pointPostedDurable, pointAppliedDurable}
}

// plan is one round of the kill matrix.
type plan struct {
	// victim is eastName, westName or victimBoth.
	victim string
	point  string
	// nth is which arrival at the point kills.
	nth int
}

// plans returns the rounds of a kill matrix, in the seed's order: every kill point for each
// shard, the kills of both shards, and then, if more rounds are asked for, whatever the seed
// picks. Fewer rounds than the matrix has cut it short, and no rounds means the matrix as it is.
func plans(r *rand.Rand, rounds int) []plan {
	var all []plan

	for _, victim := range []string{eastName, westName} {
		for _, point := range ownPoints() {
			all = append(all, plan{victim: victim, point: point})
		}

		for _, point := range []string{pointRecovered, pointBoot, pointRandom} {
			all = append(all, plan{victim: victim, point: point})
		}
	}

	for _, point := range bothPoints() {
		all = append(all, plan{victim: victimBoth, point: point})
	}

	r.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })

	if rounds <= 0 {
		rounds = len(all)
	}

	for len(all) < rounds {
		all = append(all, all[r.IntN(len(all))])
	}

	all = all[:min(rounds, len(all))]

	for i := range all {
		all[i].nth = 1 + r.IntN(5)
	}

	return all
}

// killCount is what the kills of one kind came to.
type killCount struct {
	kills int
	// lost counts the kills after which the shard came back at an earlier tick than it had
	// reported, and ticks how many ticks those lost between them.
	lost  int
	ticks uint64
}

// matrix runs a kill matrix in a world and keeps count.
type matrix struct {
	t *testing.T
	w *testWorld
	r *rand.Rand

	byPoint  map[string]*killCount
	byVictim map[string]int
	total    int
	// published counts the kills of one shard at "published", and twice those after which the
	// receiver found the message in its stream a second time.
	published int
	twice     int
}

// count notes one kill of a shard: what the process last reported, and where the next came back.
func (m *matrix) count(s *shard, point string, last, recovered report) {
	m.t.Helper()

	c := m.byPoint[point]
	if c == nil {
		c = &killCount{}
		m.byPoint[point] = c
	}

	c.kills++
	m.total++
	m.byVictim[s.name()]++

	// The snapshot writer's promise, whatever the kill: a recovery reaches every tick it called durable.
	require.GreaterOrEqual(m.t, recovered.Tick, last.Durable,
		"%s was told tick %d was durable, and came back at tick %d after a kill at %q", s.name(), last.Durable,
		recovered.Tick, point)

	if recovered.Tick < last.Tick {
		c.lost++
		c.ticks += last.Tick - recovered.Tick
	}
}

// pause waits for a time the seed picks, up to limit: where a kill from outside lands, in a tick
// or between two, is up to the seed. Nothing is synchronised by it.
func (m *matrix) pause(limit time.Duration) {
	time.Sleep(time.Duration(m.r.Int64N(int64(limit) + 1)))
}

// recoveredReport returns what the shard's process reported when its links recovered.
func recoveredReport(s *shard) report {
	s.mu.Lock()
	defer s.mu.Unlock()

	return *s.recovered
}

// run runs one round.
func (m *matrix) run(p plan) {
	m.t.Helper()

	m.w.exchanging()

	if p.victim == victimBoth {
		m.killBoth(p)

		return
	}

	s := m.w.east
	if p.victim == westName {
		s = m.w.west
	}

	m.killOne(s, p)
}

// killOne kills one shard's process at the plan's point, starts the next, and checks what the
// point makes certain.
func (m *matrix) killOne(s *shard, p plan) {
	m.t.Helper()

	w := m.w
	peer := w.other(s)
	peerBefore := peer.status()

	var last report

	switch p.point {
	case pointRandom:
		m.pause(20 * time.Millisecond)

		last = s.status()
		w.murder(s)
	case pointBoot:
		// Two kills: one from outside, and one of the process that follows, somewhere in its start.
		last = s.status()
		w.murder(s)
		w.launch(s, "")
		m.pause(400 * time.Millisecond)
		w.murder(s)

		m.total++
		m.byVictim[s.name()]++
	case pointRecovered:
		// Two kills: one from outside, and one of the process that follows, by itself, as soon as
		// its link has recovered.
		last = s.status()
		w.murder(s)
		w.launch(s, pointRecovered+":1")
		w.died(s, pointRecovered)

		m.total++
		m.byVictim[s.name()]++
	default:
		last = w.suicide(s, p.point, p.nth)

		// With a short duplicate window, the next process starts only once the window has passed:
		// the broker has then forgotten the message it accepted last, and takes it a second time.
		// This is the passing of that time, and synchronises nothing.
		if p.point == pointPublished && w.opts.duplicates > 0 {
			time.Sleep(5 * w.opts.duplicates)
		}
	}

	w.start(s)

	recovered := recoveredReport(s)
	m.count(s, p.point, last, recovered)
	m.certain(s, peer, p.point, last, recovered, peerBefore)
}

// certain checks what a kill at a point of the shard's own code makes certain about the process
// that follows.
func (m *matrix) certain(s, peer *shard, point string, killed, recovered, peerBefore report) {
	m.t.Helper()

	w := m.w

	switch point {
	case pointLostPosted, pointLostApplied:
		// The snapshot writer hung after StalledAt. The process went on for many ticks that posted,
		// or applied, and the host called none of them durable; no snapshot holds them. What they
		// posted must not have left, and what they applied must not have been acknowledged: the
		// process that follows runs those ticks again and posts something else, under another salt,
		// so either would show at the end of the scenario.
		require.GreaterOrEqual(m.t, killed.Lost, uint64(lostTicksBeforeKill), "%s", point)
		require.GreaterOrEqual(m.t, killed.Tick-killed.StalledAt, uint64(lostTicksBeforeKill), "%s", point)
		require.LessOrEqual(m.t, killed.Durable, killed.StalledAt,
			"%s: the host called tick %d durable, and %s's snapshot writer had hung after tick %d", point,
			killed.Durable, s.name(), killed.StalledAt)
		require.LessOrEqual(m.t, recovered.Tick, killed.StalledAt,
			"%s: %s came back at tick %d, and its snapshot writer had hung after tick %d", point, s.name(),
			recovered.Tick, killed.StalledAt)
	case pointPostedDurable:
		// The tick that posted was durable and nothing of it was published: it is in the outbox.
		require.Positive(m.t, recovered.Outbox, "%s: %s came back with an empty outbox", point, s.name())
	case pointPublished:
		// The broker had a message whose acknowledgement no tick had run, so it is published
		// again. Inside the duplicate window the broker says that it has it. Outside the window
		// the message is in the stream a second time, and nothing but the receiver's record of
		// what it has taken keeps it from being applied twice.
		var inside, outside bool

		w.await(s.name()+" to publish again what it had published before it was killed", func() bool {
			inside = s.status().Link.Republished > 0
			outside = peer.status().Link.Duplicates > peerBefore.Link.Duplicates

			return inside || outside
		})

		m.published++

		if outside {
			m.twice++
		}
	case pointAppliedDurable:
		// The applying tick was durable and the broker was not told: the message comes again, and
		// is found a repeat.
		w.await(s.name()+" to be delivered again what it had applied before it was killed", func() bool {
			return s.status().Link.Duplicates > 0
		})
	}
}

// killBoth kills both shards' processes: both from outside, one right after the other, or the
// first at a point of its own code and the second from outside as soon as the first is gone.
func (m *matrix) killBoth(p plan) {
	m.t.Helper()

	w := m.w

	pair := w.shards()
	if m.r.IntN(2) == 0 {
		slices.Reverse(pair)
	}

	first, second := pair[0], pair[1]
	last := []report{first.status(), second.status()}

	if p.point == pointRandom {
		m.pause(20 * time.Millisecond)

		last = []report{first.status(), second.status()}

		first.p.expected.Store(true)
		second.p.expected.Store(true)

		require.NoError(m.t, first.p.cmd.Process.Kill())
		require.NoError(m.t, second.p.cmd.Process.Kill())

		first.p.requireKilled()
		second.p.requireKilled()
	} else {
		second.p.expected.Store(true)

		last[0] = w.suicide(first, p.point, p.nth)
		last[1] = second.status()

		w.murder(second)
	}

	// They come back in the seed's order, the second while the first starts or after it serves.
	if m.r.IntN(2) == 0 {
		slices.Reverse(pair)
		slices.Reverse(last)
	}

	w.launch(pair[0], "")

	if m.r.IntN(2) == 0 {
		w.await(pair[0].name()+" to serve", pair[0].serving)
	}

	w.launch(pair[1], "")

	for i, s := range pair {
		w.await(s.name()+" to serve", s.serving)

		m.count(s, victimBoth+"/"+p.point, last[i], recoveredReport(s))
	}
}

// summary says how many kills there were, by window, by point and by victim.
func (m *matrix) summary() string {
	var b strings.Builder

	windows := make(map[string]int)

	for point, c := range m.byPoint {
		if strings.HasPrefix(point, victimBoth+"/") {
			windows["both shards at once"] += c.kills

			continue
		}

		windows[windowOf(point)] += c.kills

		// A round of a restart kill is two kills: one from outside, and the one during the restart.
		if point == pointBoot || point == pointRecovered {
			windows[windowOf(pointRandom)] += c.kills
		}
	}

	fmt.Fprintf(&b, "%d kills", m.total)

	for _, victim := range slices.Sorted(maps.Keys(m.byVictim)) {
		fmt.Fprintf(&b, ", %d of %s", m.byVictim[victim], victim)
	}

	b.WriteString("\nby window:")

	for _, window := range slices.Sorted(maps.Keys(windows)) {
		fmt.Fprintf(&b, "\n  %-50s %d", window, windows[window])
	}

	b.WriteString("\nby point (rounds, and how many came back at an earlier tick, by how many ticks in all):")

	for _, point := range slices.Sorted(maps.Keys(m.byPoint)) {
		c := m.byPoint[point]

		fmt.Fprintf(&b, "\n  %-24s %2d  lost ticks in %d (%d ticks)", point, c.kills, c.lost, c.ticks)
	}

	return b.String()
}

// seedOf returns the seed of a test: ISC_HOSTTEST_SEED, or the clock.
func seedOf(t *testing.T) uint64 {
	t.Helper()

	seed := uint64(envInt(t, "ISC_HOSTTEST_SEED", 0))
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}

	return seed
}

// TestKillMatrix kills the processes of two shards that post to each other, each kill a real
// SIGKILL followed by a new process on the same snapshot directory: each shard at every kill point
// (see the package documentation), during its restart, at times the seed picks, and both at once.
// After every kill the exchange must go on in both directions, and at the end the claim must
// hold: every message of a tick that survived was applied exactly once, in the order its sender
// posted it, both outboxes drain, and nothing was ever dead-lettered.
//
// It runs twice: with the broker's duplicate window at its default, two minutes, in which the
// broker itself drops a message published again after a kill, and at its shortest, 100ms, which a
// restart outlasts, so that the message is in the stream twice and only the receiver's record of
// what it has applied keeps it from being applied twice.
//
// It is not parallel: it shares its processors with the processes it starts.
func TestKillMatrix(t *testing.T) {
	seed := seedOf(t)

	// Every round of the matrix, unless told otherwise.
	rounds := envInt(t, "ISC_HOSTTEST_KILLS", 0)
	if testing.Short() {
		rounds = 6
	}

	t.Logf("seed %d (ISC_HOSTTEST_SEED)", seed)

	kills := 0

	for half, window := range []time.Duration{0, 100 * time.Millisecond} {
		name := "duplicate window 2m"
		if window != 0 {
			name = "duplicate window " + window.String()
		}

		t.Run(name, func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, uint64(half)))
			w := newWorld(t, worldOptions{duplicates: window})

			for _, s := range w.shards() {
				w.launch(s, "")
			}

			for _, s := range w.shards() {
				w.await(s.name()+" to serve", s.serving)
			}

			// One to three messages a tick each way, so that every tick posts, and players besides.
			w.setRate(w.east, 1, 3)
			w.setRate(w.west, 1, 3)
			w.play()

			m := &matrix{t: t, w: w, r: r, byPoint: make(map[string]*killCount), byVictim: make(map[string]int)}

			for i, p := range plans(r, rounds) {
				t.Logf("round %d: %s at %q, arrival %d", i+1, p.victim, p.point, p.nth)

				m.run(p)
			}

			w.exchanging()

			out := w.finish()

			require.Positive(t, out.east.Ledger.Sent.Count)
			require.Positive(t, out.west.Ledger.Sent.Count)

			// With the short window, a message published again after a kill got past the broker.
			if window != 0 && m.published > 0 {
				require.Positive(t, m.twice,
					"no message published again after a kill was in the receiver's stream twice: the broker's "+
						"duplicate window covered every restart, so this half tested what the other does")
			}

			t.Logf("%d kills at \"published\": after %d of them the receiver found the message in its stream twice",
				m.published, m.twice)

			t.Logf("%s\neast: tick %d, posted %d, applied %d\nwest: tick %d, posted %d, applied %d",
				m.summary(),
				out.east.Tick, out.east.Ledger.Sent.Count, out.east.Ledger.applied(),
				out.west.Tick, out.west.Ledger.Sent.Count, out.west.Ledger.applied())

			kills += m.total
		})
	}

	t.Logf("%d kills in all", kills)
}
