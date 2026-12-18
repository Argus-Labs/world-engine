package worldtest

import (
	"crypto/sha256"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/argus-labs/world-engine/world"
)

// defaultRestorePoints is how many restore points FuzzRestore tries in a long run, besides tick 0.
const defaultRestorePoints = 8

// RestorePoints sets how many steps FuzzRestore restores at, chosen at random. Zero means every
// step for runs of up to 16 steps, and 8 otherwise.
func RestorePoints(n int) Option {
	return func(c *config) { c.points = n }
}

// AllowRestoreDrift tells FuzzRestore that the game's restore hooks change state on purpose (for
// example, destroying the entities of players who were connected): a restored run is then only
// checked to keep running without error, not to match the run that never restored.
func AllowRestoreDrift() Option {
	return func(c *config) { c.drift = true }
}

// FuzzRestore runs step for i from 0 to steps-1 on one world, snapshotting after each, then for a
// set of restore points k builds a fresh world from the snapshot taken before step k, runs steps
// k onwards on it, and checks that after every step it holds the same state, by SnapshotHash, as
// the world that never restored. The snapshot of the restored world must also match the one it
// was loaded from: a restore hook that changes durable state is drift (see AllowRestoreDrift).
//
// step must act the same way for the same i, whatever world it is given: derive any randomness
// from i. Restore points are random; the seed is logged and is taken from TEST_SEED when set.
func FuzzRestore(t testing.TB, factory world.Factory, steps int, step func(w *W, i int), opts ...Option) {
	t.Helper()

	ref := New(t, factory, opts...)
	cfg := ref.cfg

	snaps := make([][]byte, steps+1)
	hashes := make([][32]byte, steps+1)

	record := func(i int) {
		snaps[i] = ref.Snapshot()
		hashes[i] = sha256.Sum256(snaps[i])
	}

	record(0)

	for i := range steps {
		step(ref, i)
		record(i + 1)
	}

	seed := restoreSeed()
	t.Logf("worldtest.FuzzRestore: seed %d (set TEST_SEED to reproduce)", seed)

	for _, k := range restorePoints(steps, cfg.points, seed) {
		if !replayFrom(t, factory, opts, k, steps, step, snaps, hashes, cfg.drift) {
			return
		}
	}
}

// replayFrom restores from the snapshot before step k and runs the remaining steps, comparing
// hashes. It reports whether the run matched.
func replayFrom(
	t testing.TB,
	factory world.Factory,
	opts []Option,
	k, steps int,
	step func(w *W, i int),
	snaps [][]byte,
	hashes [][32]byte,
	drift bool,
) bool {
	t.Helper()

	w := New(t, factory, opts...)

	if err := w.RestoreFrom(snaps[k]); err != nil {
		t.Errorf("worldtest.FuzzRestore: restore at step %d (tick %d): %v", k, w.TickNum(), err)
		return false
	}

	if !drift && w.SnapshotHash() != hashes[k] {
		t.Errorf("worldtest.FuzzRestore: restoring at step %d (tick %d) changed the state: a restore hook "+
			"wrote durable state (use AllowRestoreDrift if that is intended)", k, w.TickNum())

		return false
	}

	for i := k; i < steps; i++ {
		step(w, i)

		if !drift && w.SnapshotHash() != hashes[i+1] {
			t.Errorf("worldtest.FuzzRestore: restored at step %d, the state after step %d (tick %d) differs from "+
				"the run that never restored", k, i, w.TickNum())

			return false
		}
	}

	return true
}

func restoreSeed() uint64 {
	if s, err := strconv.ParseUint(os.Getenv("TEST_SEED"), 10, 64); err == nil {
		return s
	}

	return rand.Uint64() //nolint:gosec // test seed
}

// restorePoints chooses the steps to restore at: always 0, then every step or n at random.
func restorePoints(steps, n int, seed uint64) []int {
	const small = 16

	if n <= 0 {
		n = defaultRestorePoints
		if steps <= small {
			n = steps
		}
	}

	if n >= steps {
		points := make([]int, steps)
		for i := range points {
			points[i] = i
		}

		return points
	}

	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) //nolint:gosec // test randomness
	points := append([]int{0}, rng.Perm(steps - 1)[:n]...)

	for i := 1; i < len(points); i++ {
		points[i]++
	}

	slices.Sort(points)

	return points
}
