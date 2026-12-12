package journal_test

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// The lab is a small shard that has one of everything a journal has to carry: commands that are
// accepted, rejected and that panic, host signals, a reset with an Init system, entities with
// children whose slots are reused, a queue that holds items across ticks, state that outlives a
// reset, and a derived resource whose history shows in state.

// Tally is what the lab counts.
type Tally struct {
	Ticks uint64
	Sum   uint64
	Jobs  uint64
}

// Warmth is how many ticks the probe's cache has lived since it was last rebuilt. It makes every
// invalidation of the shard's resources visible in state, and so in the digest.
type Warmth struct {
	Age uint64
}

// Runs counts the runs the shard has hosted. It outlives a reset.
type Runs struct {
	Count uint32
}

// Cell is a row with a value.
type Cell struct {
	V uint64
}

// Job is work left for a later tick.
type Job struct {
	Due cardinal.TickNum
}

// Bump adds to the tally. A bump of zero is rejected.
type Bump struct {
	By   uint64
	Note string
}

// Poison makes the system that handles it panic.
type Poison struct{}

// Spawn spawns cells under the root.
type Spawn struct {
	N uint32
}

// Reap destroys the cells whose value Every divides.
type Reap struct {
	Every uint64
}

// Nudge is a host signal that adds to the tally.
type Nudge struct {
	By uint64
}

// Meltdown is a host signal that makes the tick panic. A signal is kept in a retry, so the retry
// panics too and the shard halts.
type Meltdown struct{}

// Whistle is the host's word that the run is over.
type Whistle struct{}

// Bumped is emitted for every accepted bump.
type Bumped struct {
	Sum uint64
}

// probeCache is the lab's derived resource.
type probeCache struct {
	built bool
	age   uint64
}

func (c *probeCache) Invalidate() {
	c.built = false
}

func (c *probeCache) Built() bool {
	return c.built
}

// Opening builds what a run starts from. It also warms the probe's cache, as an Init system that
// used a physics world would: a recovery from the first snapshot starts cold, so the live run has
// to lose that warmth too.
type Opening struct {
	Entities cardinal.Entities
	Cells    cardinal.Write[Cell]
	Runs     cardinal.WriteSingleton[Runs]
	Cache    cardinal.Res[*probeCache]
}

// Run implements the Init system.
func (s Opening) Run(cardinal.Tick) {
	root := s.Entities.Spawn(cardinal.HostIdentity)
	s.Cells.Set(root, Cell{V: 1})
	s.Runs.Mut().Count++

	cache := s.Cache.Get()
	cache.built, cache.age = true, 1000
}

// Probe writes the age of its cache into state.
type Probe struct {
	Cache cardinal.Res[*probeCache]
	Seen  cardinal.WriteSingleton[Warmth]
}

// Run implements the system.
func (s Probe) Run(cardinal.Tick) {
	cache := s.Cache.Get()
	if !cache.built {
		cache.built, cache.age = true, 0
	}

	cache.age++
	s.Seen.Set(Warmth{Age: cache.age})
}

// Counting handles the tally's inputs.
type Counting struct {
	Bumps   cardinal.Cmds[Bump]
	Poisons cardinal.Cmds[Poison]
	Nudges  cardinal.Recv[Nudge]
	Melts   cardinal.Recv[Meltdown]
	Tally   cardinal.WriteSingleton[Tally]
	Bumped  cardinal.Emit[Bumped]
	Log     cardinal.Log

	// PerturbAt is a tick on which the system computes something else. Zero means never.
	PerturbAt cardinal.TickNum
	// Defused is set in a build whose bug has been fixed: nothing panics any more.
	Defused bool
	// Refusal, when set, is what a bump of zero is rejected with instead of "nothing to add": a
	// build that answers differently and computes the same state.
	Refusal string
}

// Run implements the system.
func (s Counting) Run(tick cardinal.Tick) {
	s.Log.Info("counting")

	tally := s.Tally.Mut()
	tally.Ticks++

	if s.PerturbAt != 0 && tick.Number == s.PerturbAt {
		tally.Sum += 7
	}

	for nudge := range s.Nudges.All() {
		tally.Sum += nudge.By * 1000
	}

	if s.Melts.Len() > 0 && !s.Defused {
		panic("lab: meltdown")
	}

	s.Bumps.Each(func(cmd cardinal.Cmd[Bump]) error {
		if cmd.Body.By == 0 {
			if s.Refusal != "" {
				return cardinal.Reject(s.Refusal)
			}

			return cardinal.Reject("nothing to add")
		}

		tally.Sum += cmd.Body.By + uint64(len(cmd.Body.Note))
		s.Bumped.Send(Bumped{Sum: tally.Sum})

		return nil
	})

	s.Poisons.Each(func(cardinal.Cmd[Poison]) error {
		if s.Defused {
			return nil
		}

		panic("lab: poison")
	})
}

// Cells spawns and destroys cells.
type Cells struct {
	Spawns   cardinal.Cmds[Spawn]
	Reaps    cardinal.Cmds[Reap]
	Entities cardinal.Entities
	Cells    cardinal.Write[Cell]
}

// Run implements the system.
func (s Cells) Run(tick cardinal.Tick) {
	s.Spawns.Each(func(cmd cardinal.Cmd[Spawn]) error {
		var root cardinal.Entity
		for e := range s.Entities.OwnedBy(cardinal.HostIdentity) {
			root = e

			break
		}

		for i := range min(cmd.Body.N, 4) {
			s.Cells.Set(s.Entities.SpawnChild(root), Cell{V: uint64(tick.Number)*10 + uint64(i)})
		}

		return nil
	})

	s.Reaps.Each(func(cmd cardinal.Cmd[Reap]) error {
		if cmd.Body.Every == 0 {
			return cardinal.Reject("every what?")
		}

		for e, cell := range s.Cells.All() {
			if cell.V%cmd.Body.Every == 0 && !s.Entities.Parent(e).IsZero() {
				s.Entities.Destroy(e)
			}
		}

		return nil
	})
}

// Clerk takes the queued jobs every third tick, so that between most ticks the queue holds some.
type Clerk struct {
	Jobs  cardinal.Drain[Job]
	Tally cardinal.WriteSingleton[Tally]
}

// Run implements the system.
func (s Clerk) Run(tick cardinal.Tick) {
	if tick.Number%3 != 0 {
		return
	}

	for range s.Jobs.All() {
		s.Tally.Mut().Jobs++
	}
}

// Foreman queues a job every tick.
type Foreman struct {
	Jobs cardinal.Push[Job]
}

// Run implements the system.
func (s Foreman) Run(tick cardinal.Tick) {
	s.Jobs.Push(Job{Due: tick.Number + 3})
}

// Referee ends the run when the host says so.
type Referee struct {
	Over  cardinal.Recv[Whistle]
	Reset cardinal.Reset
}

// Run implements the system.
func (s Referee) Run(cardinal.Tick) {
	if s.Over.Len() > 0 {
		s.Reset.Request()
	}
}

// labConfig is how a lab differs from the plain one.
type labConfig struct {
	perturbAt cardinal.TickNum
	defused   bool
	refusal   string
	// log is where the shard's Log handles write. Nil means nowhere.
	log slog.Handler
}

func labModule(cfg labConfig) cardinal.ModuleDef {
	return cardinal.Module("lab",
		cardinal.Singleton[Tally](),
		cardinal.Singleton[Warmth](),
		cardinal.Singleton[Runs](cardinal.PerShard),
		cardinal.Component[Cell](),
		cardinal.Queue[Job](),
		cardinal.Command[Bump](),
		cardinal.Command[Poison](),
		cardinal.Command[Spawn](),
		cardinal.Command[Reap](),
		cardinal.Signal[Nudge](cardinal.External),
		cardinal.Signal[Meltdown](cardinal.External),
		cardinal.Signal[Whistle](cardinal.External),
		cardinal.Event[Bumped](),
		cardinal.Resource(func() *probeCache { return &probeCache{} }),
		cardinal.Init[Opening](),
		cardinal.System[Probe](),
		cardinal.System(Counting{PerturbAt: cfg.perturbAt, Defused: cfg.defused, Refusal: cfg.refusal}),
		cardinal.System[Cells](),
		cardinal.System[Clerk](),
		cardinal.System[Foreman](),
		cardinal.System[Referee](),
	)
}

// lab is a lab shard with its wire catalog.
type lab struct {
	shard   *cardinal.Shard
	catalog *wire.Catalog
	lock    string
}

func newLab(tb testing.TB) *lab {
	tb.Helper()

	return newLabWith(tb, labConfig{})
}

// newLabWith returns a lab whose systems are configured otherwise. Its types, and so its catalog
// and lock, are the plain lab's.
func newLabWith(tb testing.TB, cfg labConfig) *lab {
	tb.Helper()

	l, err := buildLab(cfg)
	require.NoError(tb, err)

	return l
}

func buildLab(cfg labConfig) (*lab, error) {
	shard, err := cardinal.NewShard(cardinal.ShardOptions{Log: cfg.log}, labModule(cfg))
	if err != nil {
		return nil, err
	}

	schema, err := wire.Reflect(shard.Schema())
	if err != nil {
		return nil, err
	}

	lock := wire.NewLock(schema)

	catalog, err := wire.Bind(shard.Schema(), lock)
	if err != nil {
		return nil, err
	}

	return &lab{shard: shard, catalog: catalog, lock: string(lock.Format())}, nil
}

// labEvery is the snapshot interval the lab tests use unless they say otherwise.
const labEvery = 16

func (l *lab) options() journal.Options {
	return journal.Options{Catalog: l.catalog, Lock: l.lock, SnapshotEvery: labEvery, KeepSnapshots: -1}
}

// start opens a journal on storage, recovers the lab's shard from it and returns its driver.
func (l *lab) start(
	tb testing.TB, storage journal.Storage, opts journal.Options,
) (*journal.Journal, *journal.Driver, journal.Recovery) {
	tb.Helper()

	j, err := journal.Open(storage, opts)
	require.NoError(tb, err)

	recovery, err := j.Recover(l.shard)
	require.NoError(tb, err)

	driver, err := journal.NewDriver(j, l.shard)
	require.NoError(tb, err)

	return j, driver, recovery
}

func testContext(tb testing.TB) context.Context {
	tb.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	tb.Cleanup(cancel)

	return ctx
}

// labMix says how often the generator adds the inputs that change a run's shape.
type labMix struct {
	// poison, whistle and meltdown are chances out of 1000 per tick.
	poison   int
	whistle  int
	meltdown int
}

// labInputs returns one tick's inputs.
func labInputs(r *rand.Rand, mix labMix) []cardinal.Input {
	var inputs []cardinal.Input

	player := func() cardinal.Identity {
		return cardinal.PlayerIdentity(fmt.Sprintf("p%d", r.IntN(3)))
	}

	for range r.IntN(4) {
		inputs = append(inputs, cardinal.Input{
			Sender: player(), Seq: r.Uint64N(1 << 20),
			Body: Bump{By: r.Uint64N(10), Note: "note"[:r.IntN(5)]},
		})
	}

	if r.IntN(10) < 3 {
		inputs = append(inputs, cardinal.Input{Sender: cardinal.HostIdentity, Body: Nudge{By: 1 + r.Uint64N(5)}})
	}

	if r.IntN(10) < 2 {
		inputs = append(inputs, cardinal.Input{
			Sender: player(), Seq: r.Uint64N(1 << 20), Body: &Spawn{N: 1 + r.Uint32N(3)},
		})
	}

	if r.IntN(100) < 15 {
		inputs = append(inputs, cardinal.Input{
			Sender: player(), Seq: r.Uint64N(1 << 20), Body: Reap{Every: r.Uint64N(5)},
		})
	}

	if r.IntN(1000) < mix.poison {
		inputs = append(inputs, cardinal.Input{Sender: player(), Seq: r.Uint64N(1 << 20), Body: Poison{}})
	}

	if r.IntN(1000) < mix.whistle {
		inputs = append(inputs, cardinal.Input{Sender: cardinal.HostIdentity, Body: Whistle{}})
	}

	if r.IntN(1000) < mix.meltdown {
		inputs = append(inputs, cardinal.Input{Sender: cardinal.HostIdentity, Body: Meltdown{}})
	}

	// A sender that may not send what it sends, and a body the shard has never heard of: both are
	// refused by the shard, and a replay has to hand it the same things to refuse.
	if r.IntN(20) == 0 {
		inputs = append(inputs, cardinal.Input{Sender: player(), Seq: 7, Body: Nudge{By: 1}})
	}

	if r.IntN(20) == 0 {
		inputs = append(inputs, cardinal.Input{Sender: player(), Seq: 8, Body: struct{ X int }{X: 1}})
	}

	if r.IntN(20) == 0 {
		inputs = append(inputs, cardinal.Input{Sender: player(), Seq: 9, Body: (*Bump)(nil)})
	}

	return inputs
}
