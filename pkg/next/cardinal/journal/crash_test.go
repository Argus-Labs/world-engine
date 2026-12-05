//go:build unix

package journal_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// The crash test runs the lab in child processes, on the file storage, and kills them with
// SIGKILL: a child kills itself at a chosen point inside a write to storage, or the parent kills
// it at a moment of its own choosing. Every child recovers from what the one before it left, says
// where it came out, and carries on from there. The parent holds the same run in memory, never
// interrupted, and checks each recovery against it.
//
// The child is this test binary, run again with only TestCrashChild in it. It talks to the parent
// through its standard output, one write per line, so that a line the child wrote is in the pipe
// when the child dies. Nothing here opens a network port.

const (
	crashEnvDir    = "M4_CRASH_DIR"
	crashEnvSeed   = "M4_CRASH_SEED"
	crashEnvBudget = "M4_CRASH_BUDGET"
	crashEnvPoint  = "M4_CRASH_POINT"
	crashEnvNth    = "M4_CRASH_NTH"
	crashEnvSync   = "M4_CRASH_SYNC"
	crashEnvPolicy = "M4_CRASH_POLICY"
	crashEnvKeep   = "M4_CRASH_KEEP"

	// crashExitDone and crashExitHalted are how a child that was not killed ends. A test binary
	// may not exit with zero from inside a test.
	crashExitDone   = 4
	crashExitHalted = 3

	// crashMarkEvery is how often, in ticks, the run asks for a snapshot outside the fixed interval.
	crashMarkEvery = 37
)

// crashPoints are the places inside the file storage's writes where a child can kill itself.
func crashPoints() []string {
	return []string{
		"segment:opened", "append:before", "append:middle", "append:after", "sync:before", "sync:after",
		"snapshot:created", "snapshot:middle", "snapshot:written", "snapshot:synced", "snapshot:renamed",
		"snapshot:done",
	}
}

// crashInputs returns the inputs of a tick of the crash test's run. They depend on the tick alone,
// so that a child that recovered to a tick knows what comes next. When the tick has halted the
// shard before, the host leaves out the signal that did it.
func crashInputs(seed uint64, tick cardinal.TickNum, defused bool) []cardinal.Input {
	r := rand.New(rand.NewPCG(seed, uint64(tick)))
	inputs := labInputs(r, labMix{poison: 60, whistle: 15, meltdown: 6}, tick)

	if !defused {
		return inputs
	}

	return slices.DeleteFunc(inputs, func(in cardinal.Input) bool {
		_, melts := in.Body.(Meltdown)

		return melts
	})
}

func crashOptions(l *lab, keep int, policy journal.SyncPolicy) journal.Options {
	opts := l.options()
	opts.KeepSnapshots = keep
	opts.Sync = policy

	return opts
}

func crashEnvInt(t *testing.T, name string) int {
	t.Helper()

	n, err := strconv.Atoi(os.Getenv(name))
	require.NoError(t, err, name)

	return n
}

// TestCrashChild is the child process of TestCrashRecovery. It recovers the lab from a directory,
// runs it on, and reports as it goes.
func TestCrashChild(t *testing.T) {
	dir := os.Getenv(crashEnvDir)
	if dir == "" {
		t.Skip("this is the child process of TestCrashRecovery")
	}

	say := func(format string, args ...any) {
		_, err := fmt.Fprintf(os.Stdout, "M4 "+format+"\n", args...)
		require.NoError(t, err)
	}

	seed := uint64(crashEnvInt(t, crashEnvSeed))
	syncEvery := crashEnvInt(t, crashEnvSync)

	storage, err := journal.NewFileStorage(dir)
	require.NoError(t, err)

	if point := os.Getenv(crashEnvPoint); point != "" {
		nth := int64(crashEnvInt(t, crashEnvNth))

		var hits atomic.Int64

		storage.SetHook(func(at string) {
			if at == point && hits.Add(1) == nth {
				_ = syscall.Kill(syscall.Getpid(), syscall.SIGKILL)

				select {}
			}
		})
	}

	policy := journal.SyncBatch
	if os.Getenv(crashEnvPolicy) == "none" {
		policy = journal.SyncNone
	}

	l := newLab(t)

	j, err := journal.Open(storage, crashOptions(l, crashEnvInt(t, crashEnvKeep), policy))
	require.NoError(t, err)

	recovery, err := j.Recover(l.shard)
	require.NoError(t, err)

	driver, err := journal.NewDriver(j, l.shard)
	require.NoError(t, err)

	var defuse cardinal.TickNum
	if recovery.Halt != nil {
		defuse = recovery.Halt.Tick
	}

	rerun := 0
	if recovery.Rerun {
		rerun = 1
	}

	say("r %d %016x %d %d %d %d %d", recovery.Tick, l.shard.Digest(), recovery.Snapshot, recovery.Replayed,
		rerun, recovery.TornBytes, defuse)

	// The uninterrupted run asks for a snapshot after every tick that crashMarkEvery divides, and
	// the crash may have come before this run's did. Asking twice changes nothing.
	if recovery.Tick > 0 && uint64(recovery.Tick)%crashMarkEvery == 0 {
		require.NoError(t, driver.Snapshot())
	}

	ctx := testContext(t)
	durable := recovery.Tick

	for range crashEnvInt(t, crashEnvBudget) {
		tick := l.shard.TickNum() + 1

		res, err := driver.Tick(cardinal.TickInput{Inputs: crashInputs(seed, tick, tick == defuse)})
		if errors.Is(err, cardinal.ErrShardHalted) {
			var halt *journal.HaltError

			require.ErrorAs(t, err, &halt)
			require.NoError(t, halt.Durable)
			say("h %d", tick)
			require.NoError(t, driver.Close(ctx))
			os.Exit(crashExitHalted)
		}

		require.NoError(t, err)

		if uint64(res.Tick)%crashMarkEvery == 0 {
			require.NoError(t, driver.Snapshot())
		}

		if syncEvery > 0 && int(tick)%syncEvery == 0 {
			require.NoError(t, j.Sync(ctx))
		}

		if d := driver.Durable(); d != durable {
			durable = d

			say("d %d", d)
		}
	}

	// The journal is not closed: closing takes a snapshot, which is an invalidation the
	// uninterrupted run does not have at this tick.
	require.NoError(t, j.Sync(ctx))
	say("d %d", driver.Durable())
	say("x %d", l.shard.TickNum())
	os.Exit(crashExitDone)
}

// crashReference is the crash test's run, uninterrupted and in memory.
type crashReference struct {
	seed    uint64
	storage *journal.MemStorage
	lab     *lab
	driver  *journal.Driver
	// digests holds the digest after every tick so far. Index 0 is the state before the first.
	digests []uint64
	defuse  cardinal.TickNum
	halts   int
}

func newCrashReference(t *testing.T, seed uint64) *crashReference {
	t.Helper()

	ref := &crashReference{seed: seed, storage: journal.NewMemStorage(), lab: newLab(t)}
	_, ref.driver, _ = ref.lab.start(t, ref.storage, crashOptions(ref.lab, -1, journal.SyncNone))
	ref.digests = []uint64{ref.lab.shard.Digest()}

	return ref
}

// extend runs the reference on until it has reached a tick.
func (ref *crashReference) extend(t *testing.T, to cardinal.TickNum) {
	t.Helper()

	for cardinal.TickNum(len(ref.digests)) <= to {
		tick := cardinal.TickNum(len(ref.digests))

		res, err := ref.driver.Tick(cardinal.TickInput{Inputs: crashInputs(ref.seed, tick, tick == ref.defuse)})
		if errors.Is(err, cardinal.ErrShardHalted) {
			// The host stops, starts again and leaves the signal out.
			require.NoError(t, ref.driver.Close(testContext(t)))

			ref.lab = newLab(t)

			var recovery journal.Recovery

			_, ref.driver, recovery = ref.lab.start(t, ref.storage, crashOptions(ref.lab, -1, journal.SyncNone))
			require.NotNil(t, recovery.Halt)
			require.Equal(t, tick, recovery.Halt.Tick)

			ref.defuse = tick
			ref.halts++

			continue
		}

		require.NoError(t, err)
		require.Equal(t, tick, res.Tick)

		ref.digests = append(ref.digests, res.Digest)

		if uint64(tick)%crashMarkEvery == 0 {
			require.NoError(t, ref.driver.Snapshot())
		}
	}
}

// crashPlan is how one child is run and how it is to die.
type crashPlan struct {
	// point and nth make the child kill itself the nth time its storage reaches point.
	point string
	nth   int
	// lines makes the parent kill the child once it has read this many of its reports, and after
	// waits a little longer than that.
	lines int
	after time.Duration
	// timer makes the parent kill the child this long after starting it.
	timer time.Duration

	budget    int
	syncEvery int
	policy    string
}

// crashResult is what the parent learned from one child.
type crashResult struct {
	killed bool
	code   int

	recovered bool
	tick      cardinal.TickNum
	digest    uint64
	rerun     bool
	torn      int
	halt      cardinal.TickNum
	// durable is the highest watermark the child reported.
	durable cardinal.TickNum
	// startup is how long the child took to recover.
	startup time.Duration
	output  string
}

// category names the way the child died, for the test's summary.
func (res *crashResult) category(plan *crashPlan) string {
	switch {
	case !res.killed && res.code == crashExitHalted:
		return "not killed: shard halted"
	case !res.killed:
		return "not killed: ran out of ticks"
	case plan.point != "":
		return "self, at " + plan.point
	case !res.recovered:
		return "parent, while starting or recovering"
	default:
		return "parent, while ticking"
	}
}

func (res *crashResult) parse(t *testing.T, fields []string) {
	t.Helper()

	num := func(i int, base int) uint64 {
		require.Greater(t, len(fields), i, "%v", fields)

		n, err := strconv.ParseUint(fields[i], base, 64)
		require.NoError(t, err, "%v", fields)

		return n
	}

	switch fields[0] {
	case "r":
		res.recovered = true
		res.tick = cardinal.TickNum(num(1, 10))
		res.digest = num(2, 16)
		res.rerun = num(5, 10) == 1
		res.torn = int(num(6, 10))
		res.halt = cardinal.TickNum(num(7, 10))
		res.durable = max(res.durable, res.tick)
	case "d":
		res.durable = max(res.durable, cardinal.TickNum(num(1, 10)))
	case "h", "x":
	default:
		require.Fail(t, "an unknown report from the child", "%v", fields)
	}
}

// runCrashChild runs one child on a directory and returns once it is dead.
func runCrashChild(t *testing.T, dir string, seed uint64, keep int, plan *crashPlan) crashResult {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashChild$", "-test.count=1")

	cmd.Env = append(os.Environ(),
		crashEnvDir+"="+dir,
		crashEnvSeed+"="+strconv.FormatUint(seed, 10),
		crashEnvBudget+"="+strconv.Itoa(plan.budget),
		crashEnvPoint+"="+plan.point,
		crashEnvNth+"="+strconv.Itoa(plan.nth),
		crashEnvSync+"="+strconv.Itoa(plan.syncEvery),
		crashEnvPolicy+"="+plan.policy,
		crashEnvKeep+"="+strconv.Itoa(keep),
	)

	var stderr bytes.Buffer

	cmd.Stderr = &stderr

	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)

	started := time.Now()

	require.NoError(t, cmd.Start())

	kill := func() { _ = cmd.Process.Kill() }

	var stuck atomic.Bool

	watchdog := time.AfterFunc(2*time.Minute, func() {
		stuck.Store(true)
		kill()
	})
	defer watchdog.Stop()

	if plan.timer > 0 {
		timer := time.AfterFunc(plan.timer, kill)
		defer timer.Stop()
	}

	var (
		res   crashResult
		other []string
		lines int
	)

	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()

		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "M4" {
			other = append(other, line)

			continue
		}

		res.parse(t, fields[1:])

		if fields[1] == "r" {
			res.startup = time.Since(started)
		}

		lines++

		if plan.lines > 0 && lines == plan.lines {
			time.Sleep(plan.after)
			kill()
		}
	}

	err = cmd.Wait()
	res.output = strings.Join(other, "\n") + "\n" + stderr.String()

	require.False(t, stuck.Load(), "the child did not end:\n%s", res.output)

	if exit, failed := errors.AsType[*exec.ExitError](err); failed {
		status, ok := exit.Sys().(syscall.WaitStatus)
		require.True(t, ok)

		res.killed = status.Signaled() && status.Signal() == syscall.SIGKILL
		res.code = exit.ExitCode()
	} else {
		require.NoError(t, err)
	}

	if !res.killed && res.code != crashExitDone && res.code != crashExitHalted {
		require.Fail(t, "the child failed", "plan %+v, exit code %d:\n%s", *plan, res.code, res.output)
	}

	return res
}

// crashPlanFor returns the plan of a chain's nth child. Three in four kill themselves inside a
// write, each point in turn; the rest are killed by the parent, by the clock or after a number of
// reports.
func crashPlanFor(r *rand.Rand, n int, startup time.Duration) crashPlan {
	points := crashPoints()

	switch slot := n % (len(points) + 4); {
	case slot < len(points):
		plan := crashPlan{point: points[slot], budget: 400, syncEvery: 1 + r.IntN(3)}

		switch {
		case strings.HasPrefix(plan.point, "segment:"):
			plan.nth = 1 + r.IntN(4)
		case strings.HasPrefix(plan.point, "snapshot:"):
			plan.nth = 1 + r.IntN(6)
		default:
			plan.nth = 1 + r.IntN(40)
		}

		// Without a sync per batch there are few syncs to die in.
		if !strings.HasPrefix(plan.point, "sync:") && r.IntN(4) == 0 {
			plan.policy = "none"
		}

		return plan
	case slot < len(points)+2:
		// The child waits for storage every few ticks, so it is still at work when the parent has
		// read what it waits for.
		plan := crashPlan{budget: 4000, syncEvery: 1 + r.IntN(4), lines: 1 + r.IntN(80)}
		plan.after = time.Duration(r.Int64N(int64(500 * time.Microsecond)))

		if r.IntN(4) == 0 {
			plan.policy = "none"
		}

		return plan
	default:
		// The child never waits for storage, and is killed somewhere between its start and a little
		// after it has recovered.
		return crashPlan{budget: 50_000, timer: time.Duration(r.Int64N(int64(startup*3/2) + 1))}
	}
}

// crashStats counts what the chains of a crash test did.
type crashStats struct {
	mu         sync.Mutex
	kills      int
	categories map[string]int
	recoveries int
	reruns     int
	torn       int
	halts      int
	ticks      int
}

// crashChain runs children on one directory, one after another, until enough of them have been
// killed, and then checks what is left.
func crashChain(t *testing.T, seed uint64, kills, keep int, stats *crashStats) {
	t.Helper()

	dir := t.TempDir()
	ref := newCrashReference(t, seed)
	r := rand.New(rand.NewPCG(seed, 0xc4a5))
	startup := 20 * time.Millisecond

	var durable cardinal.TickNum

	for n, killed := 0, 0; killed < kills; n++ {
		require.Less(t, n, kills*8, "too many children ended without being killed")

		plan := crashPlanFor(r, n, startup)
		res := runCrashChild(t, dir, seed, keep, &plan)

		stats.mu.Lock()
		stats.categories[res.category(&plan)]++
		stats.mu.Unlock()

		if res.recovered {
			// What the child recovered is a state the uninterrupted run went through, and no
			// earlier than any tick a child before it reported durable.
			ref.extend(t, res.tick)
			require.Equal(t, ref.digests[res.tick], res.digest,
				"child %d (%+v) recovered to tick %d in another state\n%s", n, plan, res.tick, res.output)
			require.GreaterOrEqual(t, res.tick, durable,
				"child %d (%+v) recovered to before a tick reported durable\n%s", n, plan, res.output)

			startup = (3*startup + res.startup) / 4

			stats.mu.Lock()
			stats.recoveries++

			if res.rerun {
				stats.reruns++
			}

			if res.torn > 0 {
				stats.torn++
			}

			if res.halt != 0 {
				stats.halts++
			}

			stats.mu.Unlock()
		}

		durable = max(durable, res.durable)

		if res.killed {
			killed++
		}
	}

	last := crashAftermath(t, dir, ref, keep, durable)

	stats.mu.Lock()
	stats.kills += kills
	stats.ticks += int(last)
	stats.mu.Unlock()
}

// crashAftermath checks the storage a chain of killed children left. It returns the tick the
// storage holds.
func crashAftermath(
	t *testing.T, dir string, ref *crashReference, keep int, durable cardinal.TickNum,
) cardinal.TickNum {
	t.Helper()

	ctx := testContext(t)

	storage, err := journal.NewFileStorage(dir)
	require.NoError(t, err)

	l := newLab(t)
	opts := crashOptions(l, keep, journal.SyncBatch)
	j, driver, recovery := l.start(t, storage, opts)

	ref.extend(t, recovery.Tick)
	require.Equal(t, ref.digests[recovery.Tick], l.shard.Digest())
	require.Equal(t, l.shard.Digest(), l.shard.RecomputeDigest())
	require.GreaterOrEqual(t, recovery.Tick, durable)
	require.Positive(t, recovery.Tick)

	if keep < 0 {
		// Nothing was dropped, so the log replays from its first tick, through every segment the
		// children left, and reproduces the uninterrupted run tick for tick.
		replica := newLab(t)
		next := cardinal.TickNum(1)

		err := j.Replay(replica.shard, 1, recovery.Tick, func(res cardinal.TickResult) {
			require.Equal(t, next, res.Tick)
			require.Equal(t, ref.digests[res.Tick], res.Digest, "tick %d", res.Tick)

			next++
		})
		require.NoError(t, err)
		require.Equal(t, recovery.Tick+1, next)
	}

	// The shard runs on past a snapshot tick, with inputs of its own from here, and is stopped
	// cleanly: the next start has nothing to replay.
	r := rand.New(rand.NewPCG(ref.seed, 0xaf7e))

	for range labEvery {
		_, err := driver.Tick(cardinal.TickInput{Inputs: labInputs(r, labMix{}, l.shard.TickNum()+1)})
		require.NoError(t, err)
	}

	require.NoError(t, driver.Close(ctx))

	storage, err = journal.NewFileStorage(dir)
	require.NoError(t, err)

	again := newLab(t)
	j2, _, second := again.start(t, storage, opts)

	assert.Equal(t, l.shard.TickNum(), second.Tick)
	assert.Zero(t, second.Replayed)
	assert.False(t, second.Rerun)
	assert.Equal(t, l.shard.Digest(), again.shard.Digest())

	// Every process that ran started its segments where the log then ended, so the segments' bases
	// never go down, however the processes before it died.
	entries, err := journal.ReadLog(ctx, storage)
	require.NoError(t, err)

	var bases []uint64

	for _, e := range entries {
		if e.Kind == "header" {
			bases = append(bases, e.Tick)
		}
	}

	require.NotEmpty(t, bases)
	assert.True(t, slices.IsSorted(bases), "segment bases %v", bases)

	if keep >= 0 {
		// Retention held through the crashes. The clean stop wrote a snapshot and dropped what it
		// made unneeded: the snapshots asked for are left, and of the segments only the first has
		// a base at or below the oldest of them.
		snapshots, err := storage.Snapshots(ctx)
		require.NoError(t, err)
		require.Len(t, snapshots, keep)

		assert.LessOrEqual(t, bases[0], snapshots[0], "segment bases %v, snapshots %v", bases, snapshots)

		for _, base := range bases[1:] {
			assert.Greater(t, base, snapshots[0], "segment bases %v, snapshots %v", bases, snapshots)
		}

		// And nothing was dropped that the oldest snapshot needs: the log replays from it to the end.
		if from := cardinal.TickNum(snapshots[0]) + 1; from <= second.Tick {
			replica := newLab(t)

			require.NoError(t, j2.Replay(replica.shard, from, second.Tick, nil))
			assert.Equal(t, l.shard.Digest(), replica.shard.Digest())
		}
	}

	require.NoError(t, j2.Close(ctx))

	return recovery.Tick
}

// TestCrashRecovery kills the journal's process at more than two hundred points, inside appends,
// inside snapshot writes and between them, and checks that what a restarted process recovers is
// every time a state of the uninterrupted run, at or after the last tick reported durable.
//
// A kill of the process leaves what the operating system was handed. What a crash of the machine
// leaves, which is less, is what TestRecoverFromEveryPrefix and
// TestRecoverAfterKillThenMachineCrash model.
func TestCrashRecovery(t *testing.T) {
	t.Parallel()

	chains := envInt(t, "M4_CRASH_CHAINS", 8)
	kills := envInt(t, "M4_CRASH_KILLS", 32)
	base := envInt(t, "M4_CRASH_BASE", 1000)
	stats := &crashStats{categories: make(map[string]int)}

	// The chains run side by side once this function has returned, and the summary is drawn up
	// when the last of them is done.
	t.Cleanup(func() { stats.report(t, chains, kills) })

	for chain := range chains {
		// Half the chains keep everything, and are replayed from the first tick at the end. The
		// other half drop old snapshots and segments as they go.
		keep := -1
		if chain%2 == 1 {
			keep = 2
		}

		t.Run(fmt.Sprintf("chain %d keeping %d", chain, keep), func(t *testing.T) {
			t.Parallel()

			crashChain(t, uint64(base+chain), kills, keep, stats)
		})
	}
}

// report logs what the chains did and checks that between them they did everything.
func (stats *crashStats) report(t *testing.T, chains, kills int) {
	t.Helper()

	names := make([]string, 0, len(stats.categories))
	for name := range stats.categories {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		t.Logf("%4d  %s", stats.categories[name], name)
	}

	t.Logf("%d kills in %d chains; %d recoveries checked: %d reran the last record, %d dropped torn bytes, "+
		"%d found a halt; %d ticks in all",
		stats.kills, chains, stats.recoveries, stats.reruns, stats.torn, stats.halts, stats.ticks)

	assert.Equal(t, chains*kills, stats.kills)

	if kills < len(crashPoints())+4 {
		return
	}

	// Every way of dying was tried.
	for _, point := range crashPoints() {
		assert.Positive(t, stats.categories["self, at "+point], point)
	}

	assert.Positive(t, stats.categories["parent, while ticking"])
	assert.Positive(t, stats.reruns)
	assert.Positive(t, stats.torn)
}
