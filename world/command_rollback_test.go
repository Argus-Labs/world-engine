package world_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type rvOuter struct{ Target world.Entity }

type rvInner struct{}

type rvNote struct{ N int64 }

type rvSeen struct{ N int64 }

// rvNestedSystem's handler writes through every handle, then calls a nested Each, recovers the
// panic that raises, and returns an error.
type rvNestedSystem struct {
	Outer world.Cmds[rvOuter]
	Inner world.Cmds[rvInner]
	HP    world.Write[rvHP]
	Clock world.WriteSingleton[rvClock]
	Ents  world.Entities
	Notes world.Send[rvNote]
	Out   world.Emit[rvSeen]
}

func (s rvNestedSystem) Run(world.Tick) {
	s.Outer.Each(func(c world.Cmd[rvOuter]) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = errRvChurn
			}
		}()

		s.HP.Mut(c.Body.Target).V = -1
		s.HP.Urgent(c.Body.Target)
		s.Clock.Mut().Count = 99
		s.HP.Set(s.Ents.Spawn("p:new"), rvHP{V: 5})
		s.Ents.Destroy(c.Body.Target)
		s.Notes.Send(rvNote{N: 1})
		s.Out.Send(rvSeen{N: 1})

		s.Inner.Each(func(world.Cmd[rvInner]) error { return nil })

		return nil
	})
}

type rvNoteSink struct {
	In world.Recv[rvNote]
	HP world.Write[rvHP]
}

func (s rvNoteSink) Run(world.Tick) {
	for range s.In.All() {
		panic("rv: a signal sent by a command that failed was delivered")
	}
}

// TestErrorAfterRecoveredNestedPanicRollsBack: a handler that recovers a panic raised
// under it (here the nested Each) and returns an error is an ordinary failed command: everything it
// wrote is undone, and Each goes on working, in this tick and the next.
func TestErrorAfterRecoveredNestedPanicRollsBack(t *testing.T) {
	t.Parallel()

	s := rvShard(t, world.Module("rv",
		world.Component[rvHP](),
		world.Singleton[rvClock](),
		world.Command[rvOuter](),
		world.Command[rvInner](),
		world.Signal[rvNote](),
		world.Event[rvSeen](),
		world.System(rvNestedSystem{}),
		world.System(rvNoteSink{}),
	))
	a := rvSpawn(t, s, "p:a", rvHP{V: 10})
	b := rvSpawn(t, s, "p:b", rvHP{V: 20})
	before := rvStateOf(s)

	for tick := range 2 {
		res, err := s.Tick(rvInputs(rvOuter{Target: a}, rvInner{}, rvOuter{Target: b})...)
		require.NoError(t, err)
		assert.Equal(t,
			[]world.ReplyCode{world.CodeInternal, world.CodeUnhandled, world.CodeInternal},
			rvCodes(res))
		assert.Empty(t, res.Changes.Tables)
		assert.Empty(t, res.Changes.Singletons)
		assert.Empty(t, res.Changes.Events)
		assert.Empty(t, res.Changes.Spawned)
		assert.Empty(t, res.Changes.Destroyed)

		after := rvStateOf(s)
		before.Tick = world.TickNum(tick + 1)
		assert.Equal(t, before, after)
		assert.Equal(t, s.Digest(), s.RecomputeDigest())
	}
}

type rvHit struct {
	Target world.Entity
	Amount int64
	Boom   bool
}

// rvGuardedSystem recovers its own panics, as a defensively written system does.
type rvGuardedSystem struct {
	Cmds world.Cmds[rvHit]
	HP   world.Write[rvHP]
}

func (s rvGuardedSystem) Run(world.Tick) {
	defer func() { _ = recover() }()

	s.Cmds.Each(func(c world.Cmd[rvHit]) error {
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
	Cmds world.Cmds[rvTap]
}

func (s rvTapSystem) Run(world.Tick) {
	s.Cmds.Each(func(world.Cmd[rvTap]) error { return nil })
}

// TestPanicSwallowedBySystemLeavesSavepointOpen: "A panic is not a rejection: it
// aborts the tick", and a command that is not accepted "leaves no trace in state". When the
// panic that unwinds through Cmds.Each is recovered by the system's own Run, the core never
// learns of it: the tick commits with the command's writes in place and the reply "unhandled",
// and tx.inEach and tx.inSavepoint stay set (commands.go, Each has no deferred cleanup). Both
// flags belong to the shard, not to the system, so from then on every Each of every system panics
// "Each called inside Each".
func TestPanicSwallowedBySystemLeavesSavepointOpen(t *testing.T) {
	t.Parallel()

	// firstTick sends the command that panics and checks that it either aborted the tick or left
	// no trace.
	firstTick := func(t *testing.T, s *world.World, e world.Entity) {
		t.Helper()

		before := rvStateOf(s)

		res, err := s.Tick(rvInputs(rvHit{Target: e, Amount: 5, Boom: true})...)
		if err != nil {
			// The spec's outcome: the tick aborted and nothing happened.
			require.ErrorIs(t, err, world.ErrTickAborted)
			require.Equal(t, before, rvStateOf(s))

			return
		}

		require.Len(t, res.Replies, 1)

		hp, _ := world.Get[rvHP](s, e)
		if !res.Replies[0].OK() {
			assert.Equal(t, int64(100), hp.V,
				"the command was replied to with %q, yet its write is in the committed state", res.Replies[0].Code)
		}
	}

	// With one command system, whose Run recovers, the damage is permanent: its own recover
	// swallows the "Each called inside Each" panic of every later tick.
	t.Run("the only command system", func(t *testing.T) {
		t.Parallel()

		s := rvShard(t, world.Module("rv",
			world.Component[rvHP](),
			world.Command[rvHit](),
			world.System(rvGuardedSystem{}),
		))
		e := rvSpawn(t, s, "p:rv", rvHP{V: 100})

		firstTick(t, s, e)

		start, _ := world.Get[rvHP](s, e)

		for i := range 3 {
			res, err := s.Tick(rvInputs(rvHit{Target: e, Amount: 1})...)
			require.NoError(t, err, "tick %d after the swallowed panic", i+2)
			assert.Equal(
				t,
				[]world.ReplyCode{world.CodeOK},
				rvCodes(res),
				"tick %d after the swallowed panic",
				i+2,
			)
		}

		hp, _ := world.Get[rvHP](s, e)
		assert.Equal(t, start.V-3, hp.V, "three clean commands after the swallowed panic")
	})

	// With an innocent command system scheduled before it, the tick with the panic still commits
	// the half-run command, and the next tick aborts in the innocent system.
	t.Run("an innocent command system runs first", func(t *testing.T) {
		t.Parallel()

		s := rvShard(t, world.Module("rv",
			world.Component[rvHP](),
			world.Command[rvTap](),
			world.Command[rvHit](),
			world.System(rvTapSystem{}),
			world.System(rvGuardedSystem{}),
		))
		e := rvSpawn(t, s, "p:rv", rvHP{V: 100})

		firstTick(t, s, e)

		res, err := s.Tick(rvInputs(rvTap{}, rvHit{Target: e, Amount: 1})...)
		require.NoError(t, err, "the tick after the swallowed panic aborted in a system that did nothing wrong")
		assert.Equal(t, []world.ReplyCode{world.CodeOK, world.CodeOK}, rvCodes(res))
	})
}

type rvPing struct{}

type rvNilRejectSystem struct {
	Cmds world.Cmds[rvPing]
}

func (s rvNilRejectSystem) Run(world.Tick) {
	s.Cmds.Each(func(world.Cmd[rvPing]) error {
		// A validation helper that returns *RejectionError found nothing wrong, and its nil
		// result was returned as an error: the classic typed-nil mistake.
		var rejection *world.RejectionError

		return rejection
	})
}

// TestTypedNilRejectionAbortsTheTick: "A returned error undoes all of it and becomes
// the reply". A handler that returns a nil *RejectionError as an error makes replyError dereference
// it (commands.go replyError: s.rejection.Message), so one command aborts the whole tick, every
// other player's commands with it.
func TestTypedNilRejectionAbortsTheTick(t *testing.T) {
	t.Parallel()

	s := rvShard(t, world.Module("rv", world.Command[rvPing](), world.System(rvNilRejectSystem{})))

	res, err := s.Tick(rvInputs(rvPing{})...)
	require.NoError(t, err, "a returned error became a tick abort")
	require.Len(t, res.Replies, 1)
	assert.Contains(t, []world.ReplyCode{world.CodeRejected, world.CodeInternal}, res.Replies[0].Code)
}

type neverReachedCmd struct{ X int32 }

// lazySystem holds Cmds but never calls Each.
type lazySystem struct {
	Cmds world.Cmds[neverReachedCmd]
}

func (lazySystem) Run(world.Tick) {}

// TestUnhandledCommandIsRejected: a command its system never passes to Each used to be marked
// done with a nil error, so the client was told it had succeeded.
func TestUnhandledCommandIsRejected(t *testing.T) {
	mod := world.Module("m",
		world.Component[hpComp](),
		world.Command[neverReachedCmd](),
		world.System(lazySystem{}),
	)

	w := worldtest.New(t, mod)
	res := w.Send(w.Player("alice"), neverReachedCmd{X: 1})
	result, err := w.TickErr()
	require.NoError(t, err)

	require.ErrorIs(t, res.Err(), world.ErrUnhandled)

	require.Len(t, result.Replies, 1)
	reply := result.Replies[0]
	assert.Equal(t, world.CodeUnhandled, reply.Code)
	assert.False(t, reply.OK())
	assert.Equal(t, w.Player("alice"), reply.Sender)
	require.ErrorIs(t, reply.Err, world.ErrUnhandled)

	// The command left nothing behind.
	assert.Empty(t, result.Changes.Tables)
	assert.Empty(t, result.Changes.Events)
}

type mutBeforeEachCmd struct {
	Add  int32
	Fail bool
}

// mutBeforeEachSystem takes Mut pointers before Each and writes through them inside commands.
type mutBeforeEachSystem struct {
	Cmds    world.Cmds[mutBeforeEachCmd]
	HP      world.Write[hpComp]
	Counter world.WriteSingleton[counterSingleton]
}

func (s mutBeforeEachSystem) Run(world.Tick) {
	var early []*hpComp
	for e := range s.HP.All() {
		early = append(early, s.HP.Mut(e))
	}

	counter := s.Counter.Mut()

	// A pointer taken inside one command and written through in a later one.
	var carried *hpComp

	s.Cmds.Each(func(c world.Cmd[mutBeforeEachCmd]) error {
		for _, hp := range early {
			hp.Current += c.Body.Add
		}

		counter.Value += int(c.Body.Add)

		if carried != nil {
			carried.Max += c.Body.Add
		}

		for e := range s.HP.All() {
			carried = s.HP.Mut(e)
			break
		}

		if c.Body.Fail {
			return world.Reject("no")
		}

		return nil
	})
}

// TestSavepointRestoresMutPointerTakenBeforeEach: a savepoint used to record only log lengths,
// so a write made inside a command through a pointer the system already held survived that
// command's rollback.
func TestSavepointRestoresMutPointerTakenBeforeEach(t *testing.T) {
	mod := world.Module("m",
		world.Component[hpComp](world.Public),
		world.Singleton[counterSingleton](),
		world.Command[mutBeforeEachCmd](),
		world.System(mutBeforeEachSystem{}),
	)

	w := worldtest.New(t, mod)
	alice := w.Player("alice")
	a := w.Spawn(alice, hpComp{Current: 1, Max: 10})
	b := w.Spawn(alice, hpComp{Current: 2, Max: 20})

	// One rejected command: nothing it wrote through the early pointers may remain.
	res := w.Send(alice, mutBeforeEachCmd{Add: 100, Fail: true})
	w.Tick()

	require.True(t, world.IsRejection(res.Err()))

	gotA, _ := worldtest.Get[hpComp](w, a)
	gotB, _ := worldtest.Get[hpComp](w, b)

	assert.Equal(t, hpComp{Current: 1, Max: 10}, gotA)
	assert.Equal(t, hpComp{Current: 2, Max: 20}, gotB)
	assert.Equal(t, 0, worldtest.GetSingleton[counterSingleton](w).Value)
	assert.Empty(t, w.Changes().Tables, "a rejected command leaves no trace in the ChangeSet")
	assert.Empty(t, w.Changes().Singletons)

	// Accept, reject, accept: only the accepted commands' writes remain, including the write the
	// third command makes through the pointer the (rejected) second command took.
	r1 := w.Send(alice, mutBeforeEachCmd{Add: 1})
	r2 := w.Send(alice, mutBeforeEachCmd{Add: 50, Fail: true})
	r3 := w.Send(alice, mutBeforeEachCmd{Add: 3})
	w.Tick()

	require.NoError(t, r1.Err())
	require.Error(t, r2.Err())
	require.NoError(t, r3.Err())

	gotA, _ = worldtest.Get[hpComp](w, a)
	gotB, _ = worldtest.Get[hpComp](w, b)
	// Commands 1 and 3 add 1+3 to Current on both rows. Command 3 also adds 3 to a's Max through
	// the carried pointer; command 2's +50 on it is undone.
	assert.Equal(t, hpComp{Current: 5, Max: 13}, gotA)
	assert.Equal(t, hpComp{Current: 6, Max: 20}, gotB)
	assert.Equal(t, 4, worldtest.GetSingleton[counterSingleton](w).Value)
}

// Take pointers in a run starting inside a page and ending two pages later.
// The first rejection also takes pointers to a new row and an existing one.
// Only the existing row survives, and the next insert reuses the vacant slot.
func TestSavepointAcrossPagesAndUndoneInserts(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	e := h.prefill(t, 220)

	var pre []fzOp

	for i := 10; i < 210; i++ {
		if i%3 != 0 { // prefill leaves every third entity without an A row.
			pre = append(pre, fzTakeA(0, e[i]))
		}
	}

	step := h.d.build(fzSpec{
		pre: pre,
		cmds: []fzCmdSpec{
			fzReject(
				fzSetA(e[10], 500), fzSetA(e[100], 501), fzWriteA(0, 502),
				fzSetA(e[0], 503), fzTakeA(1, e[0]), fzTakeA(2, e[1]),
				fzSetB(e[4], 504), fzMutB(e[4], 505),
			),
			fzAccept(fzSetA(e[3], 600), fzTakeA(1, e[3]), fzWriteA(2, 601), fzMutB(e[1], 602)),
			fzReject(fzWriteA(0, 700), fzWriteA(1, 701), fzWriteA(2, 702), fzDestroy(e[1])),
			fzAccept(fzWriteA(1, 800), fzWriteA(2, 801)),
		},
	})

	_, err := h.run(t, step, true)
	require.NoError(t, err)
	h.finish(t)
}

type reuseSlotCmd struct {
	Target world.Entity
	Keep   bool
}

type reuseSlotSystem struct {
	Cmds world.Cmds[reuseSlotCmd]
	HP   world.Write[hpComp]
}

func (s reuseSlotSystem) Run(world.Tick) {
	var retained *hpComp

	s.Cmds.Each(func(c world.Cmd[reuseSlotCmd]) error {
		if c.Body.Target.IsZero() {
			retained.Current++
			return world.Reject("rollback")
		}

		s.HP.Set(c.Body.Target, hpComp{Current: 10})

		if c.Body.Keep {
			return nil
		}

		retained = s.HP.Mut(c.Body.Target)

		return world.Reject("rollback")
	})
}

func TestRejectedWriteThroughReusedSlot(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, world.Module("slots",
		world.Component[hpComp](world.Public),
		world.Command[reuseSlotCmd](),
		world.System(reuseSlotSystem{}),
	))
	player := w.Player("alice")
	first, next := w.Spawn(player), w.Spawn(player)

	// The first insert rolls back. Another row can occupy its address
	// while the system still holds the original pointer. A later rejected
	// command must leave the replacement untouched.
	r1 := w.Send(player, reuseSlotCmd{Target: first})
	r2 := w.Send(player, reuseSlotCmd{Target: next, Keep: true})
	r3 := w.Send(player, reuseSlotCmd{})
	w.Tick()
	require.True(t, world.IsRejection(r1.Err()))
	require.NoError(t, r2.Err())
	require.True(t, world.IsRejection(r3.Err()))

	got, ok := worldtest.Get[hpComp](w, next)
	require.True(t, ok)
	assert.Equal(t, hpComp{Current: 10}, got)
}
