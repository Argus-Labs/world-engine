package journal_test

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// envInt reads a test knob from the environment.
func envInt(tb testing.TB, name string, def int) int {
	tb.Helper()

	text := os.Getenv(name)
	if text == "" {
		return def
	}

	n, err := strconv.Atoi(text)
	require.NoError(tb, err, name)

	return n
}

// arenaRun is one uninterrupted run of the arena: what every tick produced, the inputs it was
// given, and the storage as it stood after the ticks a restore will start from.
type arenaRun struct {
	ticks    cardinal.TickNum
	outcomes []outcome
	inputs   [][]cardinal.Input
	// stores holds, for each restore point, everything the journal had written once that tick
	// was durable.
	stores map[cardinal.TickNum]*journal.MemStorage
	points []cardinal.TickNum
	cover  arenaCoverage
}

// arenaCoverage counts what a run exercised, so that a run that exercised nothing cannot pass.
type arenaCoverage struct {
	deaths, rejected, reused, resets, aborts, downed int
	maxGeneration                                    uint32
	// queuedAtSnapshot counts the snapshot ticks at which the intent queue held items.
	queuedAtSnapshot int
	// children and freeSlots are the most entities with a parent, and the most free entity slots,
	// seen at a restore point.
	children, freeSlots int
}

func (c *arenaCoverage) require(t *testing.T) {
	t.Helper()

	assert.Greater(t, c.deaths, 50, "mob deaths")
	assert.Greater(t, c.reused, 50, "entity slots reused")
	assert.Greater(t, c.maxGeneration, uint32(2), "highest generation")
	assert.Positive(t, c.rejected, "rejected commands")
	assert.GreaterOrEqual(t, c.resets, 1, "resets")
	assert.GreaterOrEqual(t, c.aborts, 1, "aborted ticks")
	assert.Positive(t, c.queuedAtSnapshot, "snapshots taken with intents queued")
	assert.Positive(t, c.children, "entities with a parent at a restore point")
	assert.Positive(t, c.freeSlots, "free entity slots at a restore point")
}

// runArena runs the arena for a number of ticks with a journal, uninterrupted.
func runArena(t *testing.T, seed uint64, ticks int) *arenaRun {
	t.Helper()

	run := &arenaRun{
		ticks: cardinal.TickNum(ticks), outcomes: make([]outcome, 1, ticks+1),
		inputs: make([][]cardinal.Input, 1, ticks+1), stores: make(map[cardinal.TickNum]*journal.MemStorage),
	}
	script := newArenaScript(seed, ticks)
	run.points = restorePoints(script, ticks)

	a := newArena(t)
	storage := journal.NewMemStorage()

	opts := a.options()
	opts.OnAbort = func(cardinal.TickNum, error) { run.cover.aborts++ }

	j, driver, _ := a.start(t, storage, opts)
	hash := hasher{catalog: a.catalog}

	for tick := cardinal.TickNum(1); tick <= run.ticks; tick++ {
		inputs := script.inputs(t, a)

		res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
		require.NoError(t, err)

		run.outcomes = append(run.outcomes, hash.outcomeOf(t, res))
		run.inputs = append(run.inputs, inputs)
		run.cover.tick(a, res)

		if slices.Contains(run.points, tick) {
			require.NoError(t, j.Sync(testContext(t)))
			require.Equal(t, tick, driver.Durable())

			run.stores[tick] = storage.Clone()
			run.cover.restorePoint(a)
		}
	}

	require.NoError(t, j.Close(testContext(t)))

	return run
}

func (c *arenaCoverage) tick(a *arena, res cardinal.TickResult) {
	for _, e := range res.Changes.Spawned {
		c.maxGeneration = max(c.maxGeneration, e.Generation())

		if e.Generation() > 1 {
			c.reused++
		}
	}

	c.deaths += len(cardinal.EventsOf[combat.EnemyDeath](res.Changes))
	c.downed += len(cardinal.EventsOf[combat.PlayerDowned](res.Changes))

	for _, reply := range res.Replies {
		if reply.Code == cardinal.CodeRejected {
			c.rejected++
		}
	}

	if res.Changes.Reset {
		c.resets++
	}

	if res.Tick%arenaEvery == 0 && len(cardinal.QueueItems[combat.HealthIntent](a.shard)) > 0 {
		c.queuedAtSnapshot++
	}
}

func (c *arenaCoverage) restorePoint(a *arena) {
	view := a.shard.View()
	children := 0

	for i := range view.EntitySlots() {
		if slot := view.EntitySlot(i); slot.Alive && !slot.Parent.IsZero() {
			children++
		}
	}

	c.children = max(c.children, children)
	c.freeSlots = max(c.freeSlots, len(view.FreeList()))
}

// restorePoints picks the ticks a run is restored at: random ones, a snapshot tick, the tick
// after one, and a tick that reset the run, where the restored shard has its Init systems still
// to run.
func restorePoints(script *arenaScript, ticks int) []cardinal.TickNum {
	r := rand.New(rand.NewPCG(uint64(ticks), 0x9e57))
	last := cardinal.TickNum(ticks - 1)

	points := []cardinal.TickNum{
		min(last, cardinal.TickNum(arenaEvery*(1+r.IntN(max(1, ticks/arenaEvery-1))))),
	}
	points = append(points, min(last, points[0]+1))

	reset := last
	for tick := range script.resetAt {
		reset = min(reset, tick)
	}

	points = append(points, reset)

	for len(points) < 8 {
		points = append(points, cardinal.TickNum(1+r.IntN(ticks-1)))
	}

	slices.Sort(points)

	return slices.Compact(points)
}

// resume recovers a new arena from storage, which must bring it to the tick from.
func (run *arenaRun) resume(
	t *testing.T, storage journal.Storage, from cardinal.TickNum, prepare func(*journal.Journal),
) (*arena, *journal.Journal, *journal.Driver, error) {
	t.Helper()

	a := newArena(t)

	j, err := journal.Open(storage, a.options())
	require.NoError(t, err)

	if prepare != nil {
		prepare(j)
	}

	recovery, err := j.Recover(a.shard)
	if err != nil {
		return a, j, nil, err
	}

	require.Equal(t, from, recovery.Tick)

	driver, err := journal.NewDriver(j, a.shard)
	require.NoError(t, err)

	return a, j, driver, nil
}

// follow feeds an arena the run's recorded inputs from the tick after the one it is at up to
// until, and returns the first tick whose outcome is not the run's, or zero. With ignoreDigest the
// state digest is left out of the comparison: what is compared is what the tick did.
func (run *arenaRun) follow(
	t *testing.T, a *arena, driver *journal.Driver, until cardinal.TickNum, ignoreDigest bool,
) cardinal.TickNum {
	t.Helper()

	hash := hasher{catalog: a.catalog}

	for tick := a.shard.TickNum() + 1; tick <= until; tick++ {
		res, err := driver.Tick(cardinal.TickInput{Inputs: run.inputs[tick]})
		if err != nil {
			// Only a shard that has left the run's path can halt: the run did not.
			require.ErrorIs(t, err, cardinal.ErrShardHalted)

			return tick
		}

		got, want := hash.outcomeOf(t, res), run.outcomes[tick]
		if ignoreDigest {
			got.Digest, want.Digest = 0, 0
		}

		if got != want {
			return tick
		}
	}

	return 0
}

// TestRestoreEqualsUninterrupted: a shard recovered from the journal at any tick goes on exactly
// as the shard that was never interrupted. For every later tick the state digest, the changes,
// the events and the replies are the uninterrupted run's.
//
// The run is the Rampage combat example fed a stream of spawns, ability hits, melee swings, player
// commands (some rejected, some refused), health intents left queued, aborted ticks and resets.
// It is restored at random ticks, at a snapshot tick and the tick after, and at a tick that reset
// the run; once from each restore point, then as one run interrupted at each of them in turn, and
// then by rewinding one shard to earlier and earlier ticks, past a future it has already run.
func TestRestoreEqualsUninterrupted(t *testing.T) {
	t.Parallel()

	seeds := envInt(t, "M4_SEEDS", 12)
	ticks := envInt(t, "M4_TICKS", 600)

	for seed := range seeds {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()

			run := runArena(t, uint64(seed), ticks)
			run.cover.require(t)

			restores, compared := 0, 0

			// Each restore point on its own.
			for _, at := range run.points {
				a, j, driver, err := run.resume(t, run.stores[at].Clone(), at, nil)
				require.NoError(t, err)
				require.Zero(t, run.follow(t, a, driver, run.ticks, false), "restored at tick %d", at)
				require.NoError(t, j.Close(testContext(t)))

				restores++
				compared += int(run.ticks - at)
			}

			// One run, interrupted at every restore point in turn. What survives each interruption
			// is what was synced.
			storage, at := run.stores[run.points[0]].Clone(), run.points[0]

			for i := range run.points {
				until := run.ticks
				if i+1 < len(run.points) {
					until = run.points[i+1]
				}

				a, j, driver, err := run.resume(t, storage, at, nil)
				require.NoError(t, err)
				require.Zero(t, run.follow(t, a, driver, until, false), "interrupted at tick %d", at)
				require.NoError(t, j.Sync(testContext(t)))

				restores++
				compared += int(until - at)
				storage, at = storage.Crash(), until

				require.NoError(t, j.Close(testContext(t)))
			}

			// One shard rewound in place, each time to an earlier tick than it has already run to.
			rewound := newArena(t)
			hash := hasher{catalog: rewound.catalog}

			reader, err := journal.Open(run.stores[run.points[len(run.points)-1]], rewound.options())
			require.NoError(t, err)

			for _, at := range slices.Backward(run.points) {
				err := reader.Replay(rewound.shard, at, min(at+25, run.points[len(run.points)-1]),
					func(res cardinal.TickResult) {
						if got := hash.outcomeOf(t, res); got != run.outcomes[res.Tick] {
							require.Equal(t, run.outcomes[res.Tick], got, "rewound to tick %d", at)
						}

						compared++
					})
				require.NoError(t, err, "rewound to tick %d", at)

				restores++
			}

			t.Logf("%d restores, %d ticks compared; %+v", restores, compared, run.cover)
		})
	}
}

// refuses recovers the run at a restore point with every snapshot passed through hook, and
// reports whether the journal refused a snapshot. It may then still have recovered, from an older
// snapshot that the hook left whole and the log after it; whenever it recovers, it must have
// recovered the run's state.
func (run *arenaRun) refuses(
	t *testing.T, at cardinal.TickNum, hook func(cardinal.StateSource) cardinal.StateSource,
) bool {
	t.Helper()

	a := newArena(t)

	j, err := journal.Open(run.stores[at].Clone(), a.options())
	require.NoError(t, err)

	j.SetSourceHook(hook)

	recovery, err := j.Recover(a.shard)
	if err != nil {
		require.ErrorIs(t, err, journal.ErrNoSnapshot)

		for _, skipped := range recovery.SkippedSnapshots {
			require.ErrorIs(t, skipped.Err, journal.ErrDigest)
		}

		return true
	}

	require.Equal(t, at, recovery.Tick)
	require.Equal(t, run.outcomes[at].Digest, a.shard.Digest())
	require.NoError(t, j.Close(testContext(t)))

	for _, skipped := range recovery.SkippedSnapshots {
		require.ErrorIs(t, skipped.Err, journal.ErrDigest)
	}

	return len(recovery.SkippedSnapshots) > 0
}

// ablation is one part of a snapshot left out when it is loaded.
type ablation uint8

const (
	// noDenseOrder loads every table's rows in entity order, not in the table's own.
	noDenseOrder ablation = iota + 1
	// noFreeOrder loads the free list sorted.
	noFreeOrder
	// noDeadGenerations loads every free entity slot at its first generation.
	noDeadGenerations
	// noParents loads every entity as a root.
	noParents
)

func (m ablation) String() string {
	return [...]string{"", "dense order", "free-list order", "dead-slot generations", "parent links"}[m]
}

// ablated is a shard's state with one part left out.
type ablated struct {
	cardinal.StateView

	mode ablation
	// altered is set when what was left out made a difference to what is loaded.
	altered *bool
}

func (a *ablated) EntitySlot(i int) cardinal.EntitySlot {
	slot := a.StateView.EntitySlot(i)

	switch {
	case a.mode == noDeadGenerations && !slot.Alive && !slot.Retired && slot.Generation != 1:
		slot.Generation = 1
		*a.altered = true
	case a.mode == noParents && !slot.Parent.IsZero():
		slot.Parent = 0
		*a.altered = true
	}

	return slot
}

func (a *ablated) FreeList() []uint32 {
	free := a.StateView.FreeList()
	if a.mode != noFreeOrder || slices.IsSorted(free) {
		return free
	}

	*a.altered = true

	return slices.Sorted(slices.Values(free))
}

func (a *ablated) LoadTable(entry *cardinal.SchemaEntry, into *cardinal.TableLoader) error {
	table, ok := a.StateView.TableByName(entry.Name)
	if a.mode != noDenseOrder || !ok {
		return a.StateView.LoadTable(entry, into)
	}

	rows := make([]cardinal.Row, table.Len())
	for i := range rows {
		rows[i].Entity, rows[i].Ptr = table.Row(i)
	}

	byIndex := func(x, y cardinal.Row) int { return cmp.Compare(x.Entity.Index(), y.Entity.Index()) }
	if !slices.IsSortedFunc(rows, byIndex) {
		*a.altered = true

		slices.SortFunc(rows, byIndex)
	}

	for _, row := range rows {
		into.AppendCopy(row.Entity, row.Ptr)
	}

	return nil
}

// ablate returns a hook that makes a journal load its snapshots with one part left out.
func ablate(t *testing.T, mode ablation, altered *bool) func(cardinal.StateSource) cardinal.StateSource {
	t.Helper()

	return func(source cardinal.StateSource) cardinal.StateSource {
		// The whole state goes into a shard of its own first, which the ablated view reads.
		whole := newArena(t)
		if err := whole.shard.Load(source); err != nil {
			return source
		}

		return &ablated{StateView: whole.shard.View(), mode: mode, altered: altered}
	}
}

// TestRestoreMissingStateIsCaught is the negative control of TestRestoreEqualsUninterrupted: it
// restores from snapshots that have lost one of the things M0 found a snapshot must carry (the
// dense order of rows, the order of the free list, the generations of dead slots, parent links)
// and shows that the loss is caught, twice over.
//
// First by the journal: a snapshot that does not load to the digest it was written at is refused,
// and so is a replay that does not arrive at the digest the log records. Then, with those checks
// switched off, by the comparison the restore test makes: the restored shard's ticks stop matching
// the uninterrupted run's in what they do, not only in their digest.
func TestRestoreMissingStateIsCaught(t *testing.T) {
	t.Parallel()

	seeds := envInt(t, "M4_ABLATION_SEEDS", 4)
	ticks := envInt(t, "M4_TICKS", 600)

	runs := make([]*arenaRun, seeds)
	for seed := range runs {
		runs[seed] = runArena(t, uint64(100+seed), ticks)
	}

	for _, mode := range []ablation{noDenseOrder, noFreeOrder, noDeadGenerations, noParents} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()

			var restores, altered, wrong, diverged, lag int

			for _, run := range runs {
				for _, at := range run.points {
					restores++

					var changed bool

					if !run.refuses(t, at, ablate(t, mode, &changed)) {
						require.False(t, changed, "restored at tick %d from a snapshot without its %s", at, mode)

						continue
					}

					altered++

					// With the journal's checks off the shard is recovered, wrong, and goes on to do
					// other things than the uninterrupted run did.
					a, j, driver, err := run.resume(t, run.stores[at].Clone(), at, func(j *journal.Journal) {
						j.SetSourceHook(ablate(t, mode, &changed))
						j.TrustSnapshot()
						j.TrustLog()
					})
					if err != nil {
						// The replay of the log after the snapshot already went another way.
						var divergence *journal.DivergenceError

						require.ErrorAs(t, err, &divergence)

						wrong++
						diverged++

						continue
					}

					// A reset between the snapshot and the restore point wipes what the ablation
					// broke: the shard is then in the run's state after all, and has nothing to
					// diverge with.
					if a.shard.Digest() != run.outcomes[at].Digest {
						wrong++

						if first := run.follow(t, a, driver, run.ticks, true); first != 0 {
							diverged++
							lag += int(first - at)
						}
					}

					require.NoError(t, j.Close(testContext(t)))
				}
			}

			t.Logf("%s: %d restores; %d from a snapshot the ablation altered, every one refused by the "+
				"journal; with the checks off %d of those reached the restore point in a wrong state, "+
				"and %d of them went on to diverge in what their ticks did (mean %.1f ticks later)",
				mode, restores, altered, wrong, diverged, float64(lag)/float64(max(diverged, 1)))

			require.Positive(t, wrong)
			// M0 saw a sorted free list go unnoticed in 2 restores of 150: the next slots taken
			// happened to be the same.
			assert.GreaterOrEqual(t, diverged*10, wrong*9, "at least nine in ten diverge")
		})
	}
}
