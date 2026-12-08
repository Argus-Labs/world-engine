package cardinal_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
)

// The three tests in this file pin bugs the spike runtime had. Each failed against the spike.

type neverReachedCmd struct{ X int32 }

// lazySystem holds Cmds but never calls Each.
type lazySystem struct {
	Cmds cardinal.Cmds[neverReachedCmd]
}

func (lazySystem) Run(cardinal.Tick) {}

// TestUnhandledCommandIsRejected: a command its system never passes to Each used to be marked
// done with a nil error, so the client was told it had succeeded.
func TestUnhandledCommandIsRejected(t *testing.T) {
	mod := cardinal.Module("m",
		cardinal.Component[hpComp](),
		cardinal.Command[neverReachedCmd](),
		cardinal.System[lazySystem](),
	)

	w := cardinaltest.New(t, mod)
	res := w.Send(w.Player("alice"), neverReachedCmd{X: 1})
	result, err := w.TickErr()
	require.NoError(t, err)

	require.ErrorIs(t, res.Err(), cardinal.ErrUnhandled)

	require.Len(t, result.Replies, 1)
	reply := result.Replies[0]
	assert.Equal(t, cardinal.CodeUnhandled, reply.Code)
	assert.False(t, reply.OK())
	assert.Equal(t, w.Player("alice"), reply.Sender)
	require.ErrorIs(t, reply.Err, cardinal.ErrUnhandled)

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
	Cmds    cardinal.Cmds[mutBeforeEachCmd]
	HP      cardinal.Write[hpComp]
	Counter cardinal.WriteSingleton[counterSingleton]
}

func (s mutBeforeEachSystem) Run(cardinal.Tick) {
	var early []*hpComp
	for e := range s.HP.All() {
		early = append(early, s.HP.Mut(e))
	}

	counter := s.Counter.Mut()

	// A pointer taken inside one command and written through in a later one.
	var carried *hpComp

	s.Cmds.Each(func(c cardinal.Cmd[mutBeforeEachCmd]) error {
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
			return cardinal.Reject("no")
		}

		return nil
	})
}

// TestSavepointRestoresMutPointerTakenBeforeEach: a savepoint used to record only log lengths,
// so a write made inside a command through a pointer the system already held survived that
// command's rollback.
func TestSavepointRestoresMutPointerTakenBeforeEach(t *testing.T) {
	mod := cardinal.Module("m",
		cardinal.Component[hpComp](cardinal.Public),
		cardinal.Singleton[counterSingleton](),
		cardinal.Command[mutBeforeEachCmd](),
		cardinal.System[mutBeforeEachSystem](),
	)

	w := cardinaltest.New(t, mod)
	alice := w.Player("alice")
	a := w.Spawn(alice, hpComp{Current: 1, Max: 10})
	b := w.Spawn(alice, hpComp{Current: 2, Max: 20})

	// One rejected command: nothing it wrote through the early pointers may remain.
	res := w.Send(alice, mutBeforeEachCmd{Add: 100, Fail: true})
	w.Tick()

	require.True(t, cardinal.IsRejection(res.Err()))

	gotA, _ := cardinaltest.Get[hpComp](w, a)
	gotB, _ := cardinaltest.Get[hpComp](w, b)

	assert.Equal(t, hpComp{Current: 1, Max: 10}, gotA)
	assert.Equal(t, hpComp{Current: 2, Max: 20}, gotB)
	assert.Equal(t, 0, cardinaltest.GetSingleton[counterSingleton](w).Value)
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

	gotA, _ = cardinaltest.Get[hpComp](w, a)
	gotB, _ = cardinaltest.Get[hpComp](w, b)
	// Commands 1 and 3 add 1+3 to Current on both rows. Command 3 also adds 3 to a's Max through
	// the carried pointer; command 2's +50 on it is undone.
	assert.Equal(t, hpComp{Current: 5, Max: 13}, gotA)
	assert.Equal(t, hpComp{Current: 6, Max: 20}, gotB)
	assert.Equal(t, 4, cardinaltest.GetSingleton[counterSingleton](w).Value)
}

// TestEntityGenerationInLowWord: an Entity is index<<32 | generation, generations start at 1.
// The spike had the generation in the high word.
func TestEntityGenerationInLowWord(t *testing.T) {
	mod := cardinal.Module("m", cardinal.Component[hpComp]())
	w := cardinaltest.New(t, mod)

	first := w.Spawn("owner")
	second := w.Spawn("owner")

	assert.Equal(t, uint64(1), uint64(first)&0xFFFFFFFF, "generation 1 is the low word")
	assert.Equal(t, uint64(0), uint64(first)>>32, "index 0 is the high word")
	assert.Equal(t, cardinal.Entity(1<<32|1), second)

	assert.Equal(t, uint32(1), second.Index())
	assert.Equal(t, uint32(1), second.Generation())
	assert.Equal(t, "1v1", second.String())
	assert.False(t, second.IsZero())
	assert.True(t, cardinal.Entity(0).IsZero())
	assert.False(t, w.Alive(cardinal.Entity(0)), "the zero Entity is never valid")

	// A reused slot keeps its index and gets the next generation.
	w.Destroy(second)
	third := w.Spawn("owner")
	assert.Equal(t, uint32(1), third.Index())
	assert.Equal(t, uint32(2), third.Generation())
	assert.Equal(t, "1v2", third.String())
	assert.False(t, w.Alive(second))

	// Truncating to 32 bits keeps the generation, so two entities collide at once, not on reuse.
	assert.Equal(t, uint32(first), uint32(second))
}
