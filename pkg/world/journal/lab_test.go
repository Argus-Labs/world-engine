package journal_test

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/journal"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// The lab is a small shard that has one of everything a journal has to carry: commands that are
// accepted, rejected and that panic, host signals, a reset with an Init system, entities with
// children whose slots are reused, a queue that holds items across ticks, state that outlives a
// reset, a derived resource whose history shows in state, and two outboxes whose messages stay
// until the host's acknowledgements, which are inputs too, remove them.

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
	Due world.TickNum
}

// Bump adds to the tally. A bump of zero is rejected. It is the lab's durable command: the commit
// record of every tick that runs one holds the reply.
type Bump struct {
	By   uint64
	Note string
}

// Tree adds the numbers along its first branch to the tally. It is a type that holds itself, so
// a value of it is as deep as whoever built it made it.
type Tree struct {
	V    uint64
	Kids immutable.Slice[Tree]
}

// treeOf returns a tree with one branch of the given depth.
func treeOf(depth int) Tree {
	tree := Tree{V: 1}

	for level := 1; level < depth; level++ {
		tree = Tree{V: uint64(level) + 1, Kids: immutable.SliceOf(tree)}
	}

	return tree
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

// Parcel is a message to another shard, posted for every bump of labParcelFrom or more.
type Parcel struct {
	Sum  uint64
	Note string
}

// Receipt is a message to another shard, posted whenever the clerk has taken jobs.
type Receipt struct {
	Jobs uint64
}

// labParcelFrom is the smallest bump that posts a parcel.
const labParcelFrom = 5

// The shards the lab posts to.
var (
	labDepot  = world.ShardAddress("lab", "depot")
	labLedger = world.ShardAddress("lab", "ledger")
)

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
	Entities world.Entities
	Cells    world.Write[Cell]
	Runs     world.WriteSingleton[Runs]
	Cache    world.Res[*probeCache]
}

// Run implements the Init system.
func (s Opening) Run(world.Tick) {
	root := s.Entities.Spawn(world.HostIdentity)
	s.Cells.Set(root, Cell{V: 1})
	s.Runs.Mut().Count++

	cache := s.Cache.Get()
	cache.built, cache.age = true, 1000
}

// Probe writes the age of its cache into state.
type Probe struct {
	Cache world.Res[*probeCache]
	Seen  world.WriteSingleton[Warmth]
}

// Run implements the system.
func (s Probe) Run(world.Tick) {
	cache := s.Cache.Get()
	if !cache.built {
		cache.built, cache.age = true, 0
	}

	cache.age++
	s.Seen.Set(Warmth{Age: cache.age})
}

// Counting handles the tally's inputs.
type Counting struct {
	Bumps   world.Cmds[Bump]
	Trees   world.Cmds[Tree]
	Poisons world.Cmds[Poison]
	Nudges  world.Recv[Nudge]
	Melts   world.Recv[Meltdown]
	Tally   world.WriteSingleton[Tally]
	Bumped  world.Emit[Bumped]
	Parcels world.Post[Parcel]
	Log     world.Log

	// PerturbAt is a tick on which the system computes something else. Zero means never.
	PerturbAt world.TickNum
	// Defused is set in a build whose bug has been fixed: nothing panics any more.
	Defused bool
	// Refusal, when set, is what a bump of zero is rejected with instead of "nothing to add": a
	// build that answers differently and computes the same state.
	Refusal string
}

// Run implements the system.
func (s Counting) Run(tick world.Tick) {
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

	s.Bumps.Each(func(cmd world.Cmd[Bump]) error {
		if cmd.Body.By == 0 {
			if s.Refusal != "" {
				return world.Reject(s.Refusal)
			}

			return world.Reject("nothing to add")
		}

		tally.Sum += cmd.Body.By + uint64(len(cmd.Body.Note))
		s.Bumped.Send(Bumped{Sum: tally.Sum})

		if cmd.Body.By >= labParcelFrom {
			s.Parcels.To(labDepot, Parcel{Sum: tally.Sum, Note: cmd.Body.Note})
		}

		return nil
	})

	s.Trees.Each(func(cmd world.Cmd[Tree]) error {
		tree := cmd.Body
		tally.Sum += tree.V

		for tree.Kids.Len() > 0 {
			tree = tree.Kids.At(0)
			tally.Sum += tree.V
		}

		return nil
	})

	s.Poisons.Each(func(world.Cmd[Poison]) error {
		if s.Defused {
			return nil
		}

		panic("lab: poison")
	})
}

// Cells spawns and destroys cells.
type Cells struct {
	Spawns   world.Cmds[Spawn]
	Reaps    world.Cmds[Reap]
	Entities world.Entities
	Cells    world.Write[Cell]
}

// Run implements the system.
func (s Cells) Run(tick world.Tick) {
	s.Spawns.Each(func(cmd world.Cmd[Spawn]) error {
		var root world.Entity
		for e := range s.Entities.OwnedBy(world.HostIdentity) {
			root = e

			break
		}

		for i := range min(cmd.Body.N, 4) {
			s.Cells.Set(s.Entities.SpawnChild(root), Cell{V: uint64(tick.Number)*10 + uint64(i)})
		}

		return nil
	})

	s.Reaps.Each(func(cmd world.Cmd[Reap]) error {
		if cmd.Body.Every == 0 {
			return world.Reject("every what?")
		}

		for e, cell := range s.Cells.All() {
			if cell.V%cmd.Body.Every == 0 && !s.Entities.Parent(e).IsZero() {
				s.Entities.Destroy(e)
			}
		}

		return nil
	})
}

// Clerk takes the queued jobs every third tick, so that between most ticks the queue holds some,
// and posts a receipt for what it took.
type Clerk struct {
	Jobs     world.Drain[Job]
	Tally    world.WriteSingleton[Tally]
	Receipts world.Post[Receipt]
}

// Run implements the system.
func (s Clerk) Run(tick world.Tick) {
	if tick.Number%3 != 0 {
		return
	}

	taken := uint64(0)

	for range s.Jobs.All() {
		s.Tally.Mut().Jobs++
		taken++
	}

	if taken > 0 {
		s.Receipts.To(labLedger, Receipt{Jobs: taken})
	}
}

// Foreman queues a job every tick.
type Foreman struct {
	Jobs world.Push[Job]
}

// Run implements the system.
func (s Foreman) Run(tick world.Tick) {
	s.Jobs.Push(Job{Due: tick.Number + 3})
}

// Referee ends the run when the host says so.
type Referee struct {
	Over  world.Recv[Whistle]
	Reset world.Reset
}

// Run implements the system.
func (s Referee) Run(world.Tick) {
	if s.Over.Len() > 0 {
		s.Reset.Request()
	}
}

// labConfig is how a lab differs from the plain one.
type labConfig struct {
	perturbAt world.TickNum
	defused   bool
	refusal   string
	// log is where the shard's Log handles write. Nil means nowhere.
	log slog.Handler
}

func labModule(cfg labConfig) world.ModuleDef {
	return world.Module("lab",
		world.Singleton[Tally](),
		world.Singleton[Warmth](),
		world.Singleton[Runs](world.PerShard),
		world.Component[Cell](),
		world.Queue[Job](),
		world.Command[Bump](world.Durable()),
		world.Command[Tree](),
		world.Command[Poison](),
		world.Command[Spawn](),
		world.Command[Reap](),
		world.Signal[Nudge](world.External),
		world.Signal[Meltdown](world.External),
		world.Signal[Whistle](world.External),
		world.Event[Bumped](),
		world.Outbox[Parcel](),
		world.Outbox[Receipt](),
		world.Resource(func() *probeCache { return &probeCache{} }),
		world.Init[Opening](),
		world.System[Probe](),
		world.System(Counting{PerturbAt: cfg.perturbAt, Defused: cfg.defused, Refusal: cfg.refusal}),
		world.System[Cells](),
		world.System[Clerk](),
		world.System[Foreman](),
		world.System[Referee](),
	)
}

// lab is a lab shard with its wire catalog.
type lab struct {
	shard   *world.Shard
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
	shard, err := world.NewShard(world.ShardOptions{Log: cfg.log}, labModule(cfg))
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

// labAckLag is how many ticks after a tick the lab's host acknowledges what the tick posted, so
// that between any two ticks the outboxes hold the messages of the last ticks, unacknowledged.
const labAckLag = 2

// labForgotten reports whether the host never acknowledges what a tick posted. One tick in
// thirty-two is forgotten, so that the outboxes also hold messages far older than the lag.
func labForgotten(tick world.TickNum) bool {
	return tick%32 == 5
}

// labAcks returns the acknowledgements among a tick's inputs.
//
// The IDs are worked out from the tick number, and not from what was posted: an acknowledgement
// that names nothing does nothing, so the host may name every message a tick could have posted.
// That keeps a tick's inputs a function of the tick, which the crash test needs, and it sends the
// shard plenty of IDs that are not in its outboxes.
func labAcks(r *rand.Rand, tick world.TickNum) []world.Input {
	var inputs []world.Input

	// The value and a pointer to it are both bodies the shard takes.
	ack := func(sender world.Identity, id world.OutboxID) {
		in := world.Input{Sender: sender, Body: world.OutboxAck{ID: id}}
		if r.IntN(2) == 0 {
			in.Body = &world.OutboxAck{ID: id}
		}

		inputs = append(inputs, in)
	}

	if posted := tick - labAckLag; tick > labAckLag && !labForgotten(posted) {
		// A tick posts at most three parcels and a receipt.
		for seq := range uint32(4) {
			ack(world.HostIdentity, world.OutboxID{Tick: posted, Seq: seq})
		}
	}

	// What the shard accepts and does nothing with: a repeat in the same tick, a message this
	// very tick posts, one that will be posted later, and one acknowledged long ago.
	switch r.IntN(12) {
	case 0:
		ack(world.HostIdentity, world.OutboxID{Tick: tick - min(tick, labAckLag), Seq: 0})
	case 1:
		ack(world.HostIdentity, world.OutboxID{Tick: tick, Seq: 0})
	case 2:
		ack(world.HostIdentity, world.OutboxID{Tick: tick + 3, Seq: 1})
	case 3:
		ack(world.HostIdentity, world.OutboxID{Tick: tick / 2, Seq: 0})
	}

	// What the shard refuses: a pointer to nothing, and an acknowledgement that is not the host's.
	if r.IntN(12) == 0 {
		inputs = append(inputs, world.Input{Sender: world.HostIdentity, Body: (*world.OutboxAck)(nil)})
	}

	if r.IntN(12) == 0 {
		ack(world.PlayerIdentity("p0"), world.OutboxID{Tick: tick - min(tick, 1), Seq: 0})
	}

	return inputs
}

// labInputs returns the inputs of a tick.
func labInputs(r *rand.Rand, mix labMix, tick world.TickNum) []world.Input {
	var inputs []world.Input

	player := func() world.Identity {
		return world.PlayerIdentity(fmt.Sprintf("p%d", r.IntN(3)))
	}

	for range r.IntN(4) {
		// A note is now and then cut in the middle of a character. Nothing in the shard minds a
		// string that is not valid UTF-8, so the log must not either.
		note := "note"[:r.IntN(5)]
		if r.IntN(8) == 0 {
			note = "café"[:4]
		}

		inputs = append(inputs, world.Input{
			Sender: player(), Seq: r.Uint64N(1 << 20), Body: Bump{By: r.Uint64N(10), Note: note},
		})
	}

	// A tree, a few levels deep: a body of a type that holds itself.
	if r.IntN(10) == 0 {
		inputs = append(inputs, world.Input{
			Sender: player(), Seq: r.Uint64N(1 << 20), Body: treeOf(1 + r.IntN(4)),
		})
	}

	if r.IntN(10) < 3 {
		inputs = append(inputs, world.Input{Sender: world.HostIdentity, Body: Nudge{By: 1 + r.Uint64N(5)}})
	}

	if r.IntN(10) < 2 {
		inputs = append(inputs, world.Input{
			Sender: player(), Seq: r.Uint64N(1 << 20), Body: &Spawn{N: 1 + r.Uint32N(3)},
		})
	}

	if r.IntN(100) < 15 {
		inputs = append(inputs, world.Input{
			Sender: player(), Seq: r.Uint64N(1 << 20), Body: Reap{Every: r.Uint64N(5)},
		})
	}

	if r.IntN(1000) < mix.poison {
		inputs = append(inputs, world.Input{Sender: player(), Seq: r.Uint64N(1 << 20), Body: Poison{}})
	}

	if r.IntN(1000) < mix.whistle {
		inputs = append(inputs, world.Input{Sender: world.HostIdentity, Body: Whistle{}})
	}

	if r.IntN(1000) < mix.meltdown {
		inputs = append(inputs, world.Input{Sender: world.HostIdentity, Body: Meltdown{}})
	}

	// A sender that may not send what it sends, and a body the shard has never heard of: both are
	// refused by the shard, and a replay has to hand it the same things to refuse.
	if r.IntN(20) == 0 {
		inputs = append(inputs, world.Input{Sender: player(), Seq: 7, Body: Nudge{By: 1}})
	}

	if r.IntN(20) == 0 {
		inputs = append(inputs, world.Input{Sender: player(), Seq: 8, Body: struct{ X int }{X: 1}})
	}

	if r.IntN(20) == 0 {
		inputs = append(inputs, world.Input{Sender: player(), Seq: 9, Body: (*Bump)(nil)})
	}

	return append(inputs, labAcks(r, tick)...)
}
