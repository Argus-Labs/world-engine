package cardinal_test

// Independent M1 review (lane m1r): FINDINGS.
//
// Every test in this file is expected to FAIL on base 31f50a61 and to pass once the finding it
// names is fixed. The passing coverage tests are in review_checks_test.go. The write-up, with the
// spec sentence each finding breaks and the smallest fix, is reviews/m1-review.md.

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

func rvPlainModule() cardinal.ModuleDef {
	return cardinal.Module("rv", cardinal.Component[rvHP]())
}

// TestReviewFinding_DigestCollidesAcrossEntitySlots: the digest must tell apart any two states of
// the entity store ("generations ... are state: they are part of ... the digest"). slotTerm mixes
// the slot index and the generation/state word with one XOR before the first multiply
// (entities.go, slotTerm: mix(hashK2^idx, gen<<8|state)), so slot i at generation g has the same
// term as slot i^0x100 at generation g^1, and a free slot 0 has the same term as an unowned live
// slot 1. The terms are summed, so two shards whose slots trade those values share a digest.
func TestReviewFinding_DigestCollidesAcrossEntitySlots(t *testing.T) {
	t.Parallel()

	t.Run("two free slots 256 apart at other generations", func(t *testing.T) {
		t.Parallel()

		build := func(recycle bool) *cardinal.Shard {
			s := rvShard(t, rvPlainModule())

			var first, last cardinal.Entity

			for i := range 257 {
				e := rvSpawn(t, s, "p:a")

				switch i {
				case 0:
					first = e
				case 256:
					last = e
				}
			}

			s.Destroy(first)
			s.Destroy(last)

			if recycle {
				// Take both slots again and free them again, in the same order: the free list is
				// the same, both generations are one higher.
				again256 := rvSpawn(t, s, "p:a")
				again0 := rvSpawn(t, s, "p:a")
				require.Equal(t, rvEnt(256, 2), again256)
				require.Equal(t, rvEnt(0, 2), again0)

				s.Destroy(again0)
				s.Destroy(again256)
			}

			return s
		}

		x, y := build(false), build(true)

		// The two states differ: the same slots are free, at different generations.
		require.Equal(t, x.View().FreeList(), y.View().FreeList())
		require.Equal(t, uint32(2), x.View().EntitySlot(0).Generation)
		require.Equal(t, uint32(3), y.View().EntitySlot(0).Generation)
		require.Equal(t, uint32(2), x.View().EntitySlot(256).Generation)
		require.Equal(t, uint32(3), y.View().EntitySlot(256).Generation)
		require.NotEqual(t, rvStateOf(x), rvStateOf(y))

		assert.NotEqual(t, x.Digest(), y.Digest(),
			"two shards whose free slots hold different generations have the same digest")

		// And they do not behave alike: the next spawn gets a different ID in each.
		nextX, nextY := rvSpawn(t, x, "p:a"), rvSpawn(t, y, "p:a")
		require.NotEqual(t, nextX, nextY)
	})

	t.Run("a free slot and an unowned live slot trade generations", func(t *testing.T) {
		t.Parallel()

		// X: slot 0 free at generation 2, slot 1 alive at generation 3, owner "".
		x := rvShard(t, rvPlainModule())
		a := rvSpawn(t, x, "")
		b := rvSpawn(t, x, "")
		x.Destroy(a)
		x.Destroy(b)
		b2 := rvSpawn(t, x, "")
		require.Equal(t, rvEnt(1, 2), b2)
		x.Destroy(b2)
		require.Equal(t, rvEnt(1, 3), rvSpawn(t, x, ""))

		// Y: slot 0 free at generation 3, slot 1 alive at generation 2, owner "".
		y := rvShard(t, rvPlainModule())
		a = rvSpawn(t, y, "")
		b = rvSpawn(t, y, "")
		y.Destroy(a)
		y.Destroy(b)
		require.Equal(t, rvEnt(1, 2), rvSpawn(t, y, ""))
		a2 := rvSpawn(t, y, "")
		require.Equal(t, rvEnt(0, 2), a2)
		y.Destroy(a2)

		require.Equal(t, []uint32{0}, x.View().FreeList())
		require.Equal(t, []uint32{0}, y.View().FreeList())
		require.True(t, x.Alive(rvEnt(1, 3)))
		require.True(t, y.Alive(rvEnt(1, 2)))
		require.NotEqual(t, rvStateOf(x), rvStateOf(y))

		assert.NotEqual(t, x.Digest(), y.Digest(),
			"a shard holding entity 1v3 and one holding entity 1v2 have the same digest")
	})
}

type rvHit struct {
	Target cardinal.Entity
	Amount int64
	Boom   bool
}

// rvGuardedSystem recovers its own panics, as a defensively written system does.
type rvGuardedSystem struct {
	Cmds cardinal.Cmds[rvHit]
	HP   cardinal.Write[rvHP]
}

func (s rvGuardedSystem) Run(cardinal.Tick) {
	defer func() { _ = recover() }()

	s.Cmds.Each(func(c cardinal.Cmd[rvHit]) error {
		if hp := s.HP.Mut(c.Body.Target); hp != nil {
			hp.V -= c.Body.Amount
		}

		if c.Body.Boom {
			panic("rv: boom")
		}

		return nil
	})
}

type rvTap struct{}

// rvTapSystem is an innocent command system: it recovers nothing and never panics.
type rvTapSystem struct {
	Cmds cardinal.Cmds[rvTap]
}

func (s rvTapSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(cardinal.Cmd[rvTap]) error { return nil })
}

// TestReviewFinding_PanicSwallowedBySystemLeavesSavepointOpen: "A panic is not a rejection: it
// aborts the tick", and a command that is not accepted "leaves no trace in state". When the
// panic that unwinds through Cmds.Each is recovered by the system's own Run, the core never
// learns of it: the tick commits with the command's writes in place and the reply "unhandled",
// and tx.inEach and tx.inSavepoint stay set (commands.go, Each has no deferred cleanup). Both
// flags belong to the shard, not to the system, so from then on every Each of every system panics
// "Each called inside Each".
func TestReviewFinding_PanicSwallowedBySystemLeavesSavepointOpen(t *testing.T) {
	t.Parallel()

	// firstTick sends the command that panics and checks that it either aborted the tick or left
	// no trace.
	firstTick := func(t *testing.T, s *cardinal.Shard, e cardinal.Entity) {
		t.Helper()

		before := rvStateOf(s)

		res, err := s.Tick(rvInputs(rvHit{Target: e, Amount: 5, Boom: true}))
		if err != nil {
			// The spec's outcome: the tick aborted and nothing happened.
			require.ErrorIs(t, err, cardinal.ErrTickAborted)
			require.Equal(t, before, rvStateOf(s))

			return
		}

		require.Len(t, res.Replies, 1)

		hp, _ := cardinal.Get[rvHP](s, e)
		if !res.Replies[0].OK() {
			assert.Equal(t, int64(100), hp.V,
				"the command was replied to with %q, yet its write is in the committed state", res.Replies[0].Code)
		}
	}

	// With one command system, whose Run recovers, the damage is permanent: its own recover
	// swallows the "Each called inside Each" panic of every later tick.
	t.Run("the only command system", func(t *testing.T) {
		t.Parallel()

		s := rvShard(t, cardinal.Module("rv",
			cardinal.Component[rvHP](),
			cardinal.Command[rvHit](),
			cardinal.System[rvGuardedSystem](),
		))
		e := rvSpawn(t, s, "p:rv", rvHP{V: 100})

		firstTick(t, s, e)

		start, _ := cardinal.Get[rvHP](s, e)

		for i := range 3 {
			res, err := s.Tick(rvInputs(rvHit{Target: e, Amount: 1}))
			require.NoError(t, err, "tick %d after the swallowed panic", i+2)
			assert.Equal(
				t,
				[]cardinal.ReplyCode{cardinal.CodeOK},
				rvCodes(res),
				"tick %d after the swallowed panic",
				i+2,
			)
		}

		hp, _ := cardinal.Get[rvHP](s, e)
		assert.Equal(t, start.V-3, hp.V, "three clean commands after the swallowed panic")
	})

	// With an innocent command system scheduled before it, the tick with the panic still commits
	// the half-run command, and the next tick aborts in the innocent system.
	t.Run("an innocent command system runs first", func(t *testing.T) {
		t.Parallel()

		s := rvShard(t, cardinal.Module("rv",
			cardinal.Component[rvHP](),
			cardinal.Command[rvTap](),
			cardinal.Command[rvHit](),
			cardinal.System[rvTapSystem](),
			cardinal.System[rvGuardedSystem](),
		))
		e := rvSpawn(t, s, "p:rv", rvHP{V: 100})

		firstTick(t, s, e)

		res, err := s.Tick(rvInputs(rvTap{}, rvHit{Target: e, Amount: 1}))
		require.NoError(t, err, "the tick after the swallowed panic aborted in a system that did nothing wrong")
		assert.Equal(t, []cardinal.ReplyCode{cardinal.CodeOK, cardinal.CodeOK}, rvCodes(res))
	})
}

// rvRough says two values are equal when they round to the same whole number.
type rvRough struct{ F float64 }

func (r rvRough) Equal(o rvRough) bool { return math.Round(r.F) == math.Round(o.F) }

type rvRoughState struct{ F float64 }

func (r rvRoughState) Equal(o rvRoughState) bool { return math.Round(r.F) == math.Round(o.F) }

type rvNudge struct {
	Target cardinal.Entity
	F      float64
}

type rvNudgeSystem struct {
	Cmds  cardinal.Cmds[rvNudge]
	Rough cardinal.Write[rvRough]
	State cardinal.WriteSingleton[rvRoughState]
}

func (s rvNudgeSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[rvNudge]) error {
		s.Rough.Set(c.Body.Target, rvRough{F: c.Body.F})
		s.State.Set(rvRoughState{F: c.Body.F})

		return nil
	})
}

// TestReviewFinding_ChangeSetMissesWritesHiddenByUserEqual: "A row is changed if and only if its
// value at commit differs from its value at tick start", and the ChangeSet is "Accurate". A type's
// own Equal method is consulted for the ChangeSet (table.go commitShadowed, singleton.go commit)
// while the digest follows the bits, so a write the method calls "equal" changes the state and the
// digest and is in no ChangeSet. A replica that applies every ChangeSet then holds a state the
// shard does not. (TestDirtyRuleIsBitwise pins this behaviour: it is deliberate, from the M1
// brief's "prefer Equal". It contradicts plan 2.4 and 2.6.)
func TestReviewFinding_ChangeSetMissesWritesHiddenByUserEqual(t *testing.T) {
	t.Parallel()

	s := rvShard(t, cardinal.Module("rv",
		cardinal.Component[rvRough](),
		cardinal.Singleton[rvRoughState](),
		cardinal.Command[rvNudge](),
		cardinal.System[rvNudgeSystem](),
	))
	e := rvSpawn(t, s, "p:rv", rvRough{F: 1})
	require.NoError(t, cardinal.SetSingleton(s, rvRoughState{F: 1}))

	// The replica: what a client that applied every ChangeSet since this baseline holds.
	replicaRow, replicaState := rvRough{F: 1}, rvRoughState{F: 1}

	res, err := s.Tick(rvInputs(rvNudge{Target: e, F: 1.25}))
	require.NoError(t, err)
	require.Equal(t, []cardinal.ReplyCode{cardinal.CodeOK}, rvCodes(res))

	for _, change := range res.Changes.Tables {
		for _, row := range change.Updated {
			if row.Entity == e {
				replicaRow = *(*rvRough)(row.Ptr)
			}
		}
	}

	for _, change := range res.Changes.Singletons {
		replicaState = *(*rvRoughState)(change.Ptr)
	}

	row, _ := cardinal.Get[rvRough](s, e)
	state, _ := cardinal.GetSingleton[rvRoughState](s)

	require.InDelta(t, 1.25, row.F, 0, "the write happened")
	assert.Equal(t, row, replicaRow, "the shard's row changed and no ChangeSet said so")
	assert.Equal(t, state, replicaState, "the shard's singleton changed and no ChangeSet said so")
}

// rvTouchy has an Equal method that panics on a value a system can write.
type rvTouchy struct{ V int64 }

func (r rvTouchy) Equal(o rvTouchy) bool {
	if o.V < 0 {
		panic("rv: rvTouchy.Equal: negative")
	}

	return r.V == o.V
}

type rvPoke struct {
	Target cardinal.Entity
	V      int64
}

type rvPokeSystem struct {
	Cmds   cardinal.Cmds[rvPoke]
	Touchy cardinal.Write[rvTouchy]
}

func (s rvPokeSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[rvPoke]) error {
		s.Touchy.Set(c.Body.Target, rvTouchy{V: c.Body.V})

		return nil
	})
}

// TestReviewFinding_PanicInUserEqualTearsTheCommit: Tick's contract is "If a system panics, Tick
// returns an *AbortError ... and the shard is exactly as it was". A type's Equal method is game
// code the core calls from commit, after s.tickNum was advanced and outside runSystem's recover
// (shard.go tick: s.tickNum = tick.Number; s.commit()). A panic there escapes Tick and leaves the
// shard half committed: tick number advanced, digest stale, the tables before it committed.
func TestReviewFinding_PanicInUserEqualTearsTheCommit(t *testing.T) {
	t.Parallel()

	s := rvShard(t, cardinal.Module("rv",
		cardinal.Component[rvHP](),
		cardinal.Component[rvTouchy](),
		cardinal.Command[rvPoke](),
		cardinal.System[rvPokeSystem](),
	))
	e := rvSpawn(t, s, "p:rv", rvHP{V: 1}, rvTouchy{V: 1})
	before := rvStateOf(s)

	var err error

	escaped := rvPanicOf(func() { _, err = s.Tick(rvInputs(rvPoke{Target: e, V: -1})) })

	assert.Nil(t, escaped, "a panic in game code escaped Tick instead of aborting the tick")

	if escaped != nil || err != nil {
		assert.Equal(t, before, rvStateOf(s), "the tick did not commit, yet the state moved")
	}

	assert.Equal(t, s.Digest(), s.RecomputeDigest(), "the digest no longer describes the state")
}

// TestReviewFinding_LoadOfOwnViewWipesTables: Load "replaces the shard's whole state with src ...
// If src is not a valid state, Load returns an error ... and the shard is unchanged". A view reads
// the shard live, and load clears each table before asking the source for its rows (view.go load:
// tbl.clearRows(); src.LoadTable(...)), so s.Load(s.View()) returns nil and leaves every table
// empty while the entities stay alive.
func TestReviewFinding_LoadOfOwnViewWipesTables(t *testing.T) {
	t.Parallel()

	s := rvShard(t, rvPlainModule())
	for i := range 5 {
		rvSpawn(t, s, "p:a", rvHP{V: int64(i)})
	}

	before := rvStateOf(s)
	require.Len(t, before.Tables["rv.rvHP"], 5)

	if err := s.Load(s.View()); err != nil {
		require.ErrorIs(t, err, cardinal.ErrInvalidState)
	}

	assert.Equal(t, before, rvStateOf(s), "loading a shard's own view must be refused or change nothing")
	assert.Equal(t, s.Digest(), s.RecomputeDigest())
}

// TestReviewFinding_LoadPanicsOnMalformedSource: a source that is not a valid state must get
// "an error wrapping ErrInvalidState and the shard is unchanged". Load restores its undo
// checkpoint only on a returned error (view.go Load), and validates nothing about the source
// before using it, so these sources panic instead, and the last one leaves the entity store
// half overwritten.
func TestReviewFinding_LoadPanicsOnMalformedSource(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T) (*cardinal.Shard, rvState) {
		t.Helper()

		s := rvShard(t, rvPlainModule())
		for i := range 3 {
			rvSpawn(t, s, "p:a", rvHP{V: int64(i)})
		}

		return s, rvStateOf(s)
	}

	t.Run("nil source", func(t *testing.T) {
		t.Parallel()

		s, before := build(t)

		var err error

		escaped := rvPanicOf(func() { err = s.Load(nil) })
		assert.Nil(t, escaped, "Load(nil) panicked")

		if escaped == nil {
			require.ErrorIs(t, err, cardinal.ErrInvalidState)
		}

		assert.Equal(t, before, rvStateOf(s))
	})

	t.Run("negative slot count", func(t *testing.T) {
		t.Parallel()

		s, before := build(t)

		var err error

		escaped := rvPanicOf(func() { err = s.Load(&rvSource{count: -1}) })
		assert.Nil(t, escaped, "Load panicked on a negative EntitySlots")

		if escaped == nil {
			require.ErrorIs(t, err, cardinal.ErrInvalidState)
		}

		assert.Equal(t, before, rvStateOf(s))
	})

	t.Run("a source that fails part way leaves the shard changed", func(t *testing.T) {
		t.Parallel()

		s, before := build(t)

		// The source says it has five slots and holds two: a truncated snapshot.
		src := &rvSource{count: 5, slots: []cardinal.EntitySlot{{Generation: 7}, {Generation: 7}}, free: []uint32{0, 1}}

		_ = rvPanicOf(func() { _ = s.Load(src) })

		assert.Equal(t, before, rvStateOf(s), "a Load that did not succeed changed the shard")
		assert.Equal(t, s.Digest(), s.RecomputeDigest())
	})
}

type rvPing struct{}

type rvNilRejectSystem struct {
	Cmds cardinal.Cmds[rvPing]
}

func (s rvNilRejectSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(cardinal.Cmd[rvPing]) error {
		// A validation helper that returns *RejectionError found nothing wrong, and its nil
		// result was returned as an error: the classic typed-nil mistake.
		var rejection *cardinal.RejectionError

		return rejection
	})
}

// TestReviewFinding_TypedNilRejectionAbortsTheTick: "A returned error undoes all of it and becomes
// the reply". A handler that returns a nil *RejectionError as an error makes replyError dereference
// it (commands.go replyError: s.rejection.Message), so one command aborts the whole tick, every
// other player's commands with it.
func TestReviewFinding_TypedNilRejectionAbortsTheTick(t *testing.T) {
	t.Parallel()

	s := rvShard(t, cardinal.Module("rv", cardinal.Command[rvPing](), cardinal.System[rvNilRejectSystem]()))

	res, err := s.Tick(rvInputs(rvPing{}))
	require.NoError(t, err, "a returned error became a tick abort")
	require.Len(t, res.Replies, 1)
	assert.Contains(t, []cardinal.ReplyCode{cardinal.CodeRejected, cardinal.CodeInternal}, res.Replies[0].Code)
}

type rvPtrHandleSystem struct {
	HP *cardinal.Write[rvHP]
}

func (rvPtrHandleSystem) Run(cardinal.Tick) {}

type rvArrayHandleSystem struct {
	HP [1]cardinal.Write[rvHP]
}

func (s rvArrayHandleSystem) Run(cardinal.Tick) { _ = s.HP[0].Len() }

// TestReviewFinding_HandlesTheBinderCannotReach: NewShard "validates manifests, binds systems".
// A handle the binder cannot fill must be a startup error. A pointer to a handle makes NewShard
// panic (system.go bindHandleField calls a value method on the nil pointer [reflect.Zero] made). A
// handle inside an array is silently left unbound, and the system then panics on every tick.
func TestReviewFinding_HandlesTheBinderCannotReach(t *testing.T) {
	t.Parallel()

	t.Run("pointer to a handle", func(t *testing.T) {
		t.Parallel()

		var err error

		escaped := rvPanicOf(func() {
			_, err = cardinal.NewShard(cardinal.ShardOptions{},
				cardinal.Module("rv", cardinal.Component[rvHP](), cardinal.System[rvPtrHandleSystem]()))
		})

		assert.Nil(t, escaped, "NewShard panicked")

		if escaped == nil {
			assert.Error(t, err)
		}
	})

	t.Run("handle inside an array", func(t *testing.T) {
		t.Parallel()

		s, err := cardinal.NewShard(cardinal.ShardOptions{},
			cardinal.Module("rv", cardinal.Component[rvHP](), cardinal.System[rvArrayHandleSystem]()))
		if err != nil {
			return // refused at startup: correct
		}

		_, err = s.Tick(cardinal.TickInput{})
		assert.NoError(t, err, "NewShard accepted the system and left its handle unbound")
	})
}

type rvSecondSender struct {
	Out cardinal.Send[rvEcho]
}

func (s rvSecondSender) Run(cardinal.Tick) { s.Out.Send(rvEcho{N: 2}) }

type rvFirstEmitter struct {
	Out cardinal.Emit[rvSeen]
}

func (s rvFirstEmitter) Run(cardinal.Tick) { s.Out.Send(rvSeen{N: 1}) }

type rvSecondEmitter struct {
	Out cardinal.Emit[rvSeen]
}

func (s rvSecondEmitter) Run(cardinal.Tick) { s.Out.Send(rvSeen{N: 2}) }

// TestReviewFinding_WaveAnalysisIgnoresStreamOrder: ScheduledSystem.Wave is "an analysis of what
// could run side by side". Stream order is "schedule order, then send order", and events leave in
// emission order, so two systems that send one signal, or emit one event, cannot run side by side:
// the order of the stream would depend on who ran first. accessSet.conflicts (system.go) compares
// sends with recvs only and ignores emits, so it puts both pairs in one wave.
func TestReviewFinding_WaveAnalysisIgnoresStreamOrder(t *testing.T) {
	t.Parallel()

	s := rvShard(t, cardinal.Module("rv",
		cardinal.Signal[rvEcho](),
		cardinal.Event[rvSeen](),
		cardinal.Singleton[rvEchoLastLog](),
		cardinal.System[rvEchoFirst](),
		cardinal.System[rvSecondSender](),
		cardinal.System[rvFirstEmitter](),
		cardinal.System[rvSecondEmitter](),
		cardinal.System[rvEchoLast](),
	))

	waves := map[string]int{}
	for _, sys := range s.Schedule() {
		waves[sys.Name] = sys.Wave
	}

	require.Len(t, waves, 5)
	assert.NotEqual(t, waves["rv.rvEchoFirst"], waves["rv.rvSecondSender"],
		"two systems that send the same signal are in one wave")
	assert.NotEqual(t, waves["rv.rvFirstEmitter"], waves["rv.rvSecondEmitter"],
		"two systems that emit the same event are in one wave")
}

type rvFloats struct {
	F64 float64
	F32 float32
	Arr [2]float64
	L   cardinal.List[float64]
}

type rvFloatState struct{ F float64 }

type rvSetFloats struct {
	Target cardinal.Entity
	V      rvFloats
}

type rvSetFloatsSystem struct {
	Cmds  cardinal.Cmds[rvSetFloats]
	T     cardinal.Write[rvFloats]
	State cardinal.WriteSingleton[rvFloatState]
}

func (s rvSetFloatsSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[rvSetFloats]) error {
		s.T.Set(c.Body.Target, c.Body.V)
		s.State.Set(rvFloatState{F: c.Body.V.F64})

		return nil
	})
}

// TestReviewFinding_DigestAndDirtyRuleSeeNaNBits: plan 2.6 says "The encoder writes one canonical
// NaN", and experiment M0-E3 concluded "The digest must not hash raw NaN bits": 0.0/0.0, Inf-Inf
// and Sqrt(-1) give 0xfff8000000000000 on amd64 and 0x7ff8000000000000 on arm64, so the same game
// logic stores different bits on the two architectures. The type plan hashes and compares floats
// by their raw bits (typeplan.go collect: floats are opMem), so two shards that hold "a NaN" in
// the same place have different digests, and overwriting one NaN with another is reported as a
// change that the wire, which carries one canonical NaN, cannot show.
//
// The two NaNs are built from their bits, so this runs the same on any architecture.
func TestReviewFinding_DigestAndDirtyRuleSeeNaNBits(t *testing.T) {
	t.Parallel()

	const (
		amd64NaN = 0xfff8000000000000 // what 0.0/0.0 gives on amd64
		arm64NaN = 0x7ff8000000000000 // and on arm64
	)

	nans := func(bits64 uint64, bits32 uint32) rvFloats {
		f := math.Float64frombits(bits64)

		return rvFloats{F64: f, F32: math.Float32frombits(bits32), Arr: [2]float64{1, f}, L: cardinal.ListOf(2, f)}
	}

	onAMD, onARM := nans(amd64NaN, 0xffc00000), nans(arm64NaN, 0x7fc00000)

	mod := cardinal.Module("rv",
		cardinal.Component[rvFloats](),
		cardinal.Singleton[rvFloatState](),
		cardinal.Command[rvSetFloats](),
		cardinal.System[rvSetFloatsSystem](),
	)

	a, b := rvShard(t, mod), rvShard(t, mod)
	e := rvSpawn(t, a, "p:a", onAMD)
	require.Equal(t, e, rvSpawn(t, b, "p:a", onARM))
	require.NoError(t, cardinal.SetSingleton(a, rvFloatState{F: onAMD.F64}))
	require.NoError(t, cardinal.SetSingleton(b, rvFloatState{F: onARM.F64}))

	// The bits went in as written: the two rows really hold different NaNs.
	gotA, _ := cardinal.Get[rvFloats](a, e)
	gotB, _ := cardinal.Get[rvFloats](b, e)

	require.Equal(t, uint64(amd64NaN), math.Float64bits(gotA.F64))
	require.Equal(t, uint64(arm64NaN), math.Float64bits(gotB.F64))
	require.Equal(t, uint32(0xffc00000), math.Float32bits(gotA.F32))
	require.Equal(t, uint32(0x7fc00000), math.Float32bits(gotB.F32))

	assert.Equal(t, a.Digest(), b.Digest(),
		"the same state, with the NaN each architecture generates, has two digests")

	// One NaN over another is not a change the wire can carry.
	res, err := a.Tick(rvInputs(rvSetFloats{Target: e, V: onARM}))
	require.NoError(t, err)
	require.Equal(t, []cardinal.ReplyCode{cardinal.CodeOK}, rvCodes(res))
	assert.Empty(t, res.Changes.Tables, "a NaN written over a NaN was reported as a changed row")
	assert.Empty(t, res.Changes.Singletons, "a NaN written over a NaN was reported as a changed singleton")

	// Negative zero is a different value on the wire, and must stay one here.
	zero, negZero := rvShard(t, mod), rvShard(t, mod)
	rvSpawn(t, zero, "p:a", rvFloats{})
	rvSpawn(t, negZero, "p:a", rvFloats{F64: math.Copysign(0, -1)})
	require.NotEqual(t, zero.Digest(), negZero.Digest(), "+0 and -0 differ on the wire")
}
