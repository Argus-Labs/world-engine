package cardinal_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
)

// changeOf returns the ChangeSet's entry for a table, or a zero entry when the table did not
// change.
func changeOf(res cardinal.TickResult, name string) cardinal.TableChange {
	for _, change := range res.Changes.Tables {
		if change.Name == name {
			return change
		}
	}

	return cardinal.TableChange{}
}

func changedSingletons(res cardinal.TickResult) []string {
	var out []string
	for _, change := range res.Changes.Singletons {
		out = append(out, change.Name)
	}

	return out
}

// TestChangeSetEqualsModelDiff: the ChangeSet a tick returns is the difference between the state
// before the tick and the state after it, and nothing else. Every case runs through the harness,
// which compares the ChangeSet with the diff of a plain-map model, and then pins the outcome by
// hand. FuzzShardVsModel checks the same property on arbitrary ticks.
//
// The harness's starting population e has, for entity e[i], an fzA row holding i unless i is a
// multiple of 3, and an fzB row built from i unless i%5 is 4.
func TestChangeSetEqualsModelDiff(t *testing.T) {
	t.Parallel()

	type specFunc = func(h *fzHarness, e []cardinal.Entity) fzSpec

	run := func(t *testing.T, spec specFunc) (cardinal.TickResult, []cardinal.Entity) {
		t.Helper()

		h := newFzHarness(t, nil)
		e := h.prefill(t, 12)

		res, err := h.run(t, h.d.build(spec(h, e)), true)
		require.NoError(t, err)

		h.finish(t)

		return res, e
	}

	t.Run("a row changed only if its value at commit differs from its value at tick start", func(t *testing.T) {
		t.Parallel()

		res, e := run(t, func(_ *fzHarness, e []cardinal.Entity) fzSpec {
			return fzSpec{pre: []fzOp{
				fzTakeA(0, e[1]),                                  // Mut, never written through
				fzTakeA(1, e[2]), fzWriteA(1, 99), fzWriteA(1, 2), // written, then written back
				fzSetA(e[4], 4),   // set to the value it holds
				fzSetA(e[5], 55),  // changed
				fzSetB(e[1], 1),   // a List rebuilt with the same elements
				fzSetB(e[11], 11), // a NaN replaced by the same NaN
				fzMutB(e[2], 0),   // changed: one more element
			}}
		})

		a, b := changeOf(res, "fz.fzA"), changeOf(res, "fz.fzB")
		assert.Equal(t, []cardinal.Entity{e[5]}, rowEntities(a.Updated))
		assert.Empty(t, a.Inserted)
		assert.Empty(t, a.Deleted)
		assert.Equal(t, []cardinal.Entity{e[2]}, rowEntities(b.Updated))
		assert.Empty(t, b.Inserted)
		assert.Empty(t, b.Deleted)
		assert.Equal(t, int64(55), (*fzA)(a.Updated[0].Ptr).V)
		assert.True(t, math.IsNaN(bValue(11).F), "the case above must hold a NaN")
	})

	t.Run("insert, update, delete", func(t *testing.T) {
		t.Parallel()

		res, e := run(t, func(_ *fzHarness, e []cardinal.Entity) fzSpec {
			return fzSpec{pre: []fzOp{fzSetA(e[0], 7), fzSetA(e[1], 8), fzDeleteA(e[2])}}
		})

		a := changeOf(res, "fz.fzA")
		assert.Equal(t, []cardinal.Entity{e[0]}, rowEntities(a.Inserted))
		assert.Equal(t, []cardinal.Entity{e[1]}, rowEntities(a.Updated))
		assert.Equal(t, []cardinal.Entity{e[2]}, a.Deleted)
		assert.Equal(t, cardinal.Public, a.Visibility)
		assert.Equal(t, 3, a.Entry.SyncEvery)
		assert.Empty(t, changeOf(res, "fz.fzB").Name, "fzB did not change")
	})

	t.Run("what comes and goes inside the tick is not reported", func(t *testing.T) {
		t.Parallel()

		res, e := run(t, func(h *fzHarness, e []cardinal.Entity) fzSpec {
			born := h.nextSpawns(1)[0]

			return fzSpec{pre: []fzOp{
				fzSetA(e[0], 1), fzDeleteA(e[0]), // inserted and deleted
				fzSpawn(), fzSetA(born, 1), fzSetB(born, 2), fzDestroy(born), // spawned and destroyed
				fzDeleteA(e[1]), fzSetA(e[1], 1), // deleted and set back to what it held
				fzDeleteA(e[2]), fzSetA(e[2], 50), // deleted and set to something else: an update
			}}
		})

		a := changeOf(res, "fz.fzA")
		assert.Equal(t, []cardinal.Entity{e[2]}, rowEntities(a.Updated))
		assert.Empty(t, a.Inserted)
		assert.Empty(t, a.Deleted)
		assert.Empty(t, changeOf(res, "fz.fzB").Name)
		assert.Empty(t, res.Changes.Spawned)
		assert.Empty(t, res.Changes.Destroyed)
	})

	t.Run("destroy deletes the entity's row in every table", func(t *testing.T) {
		t.Parallel()

		var born cardinal.Entity

		res, e := run(t, func(h *fzHarness, e []cardinal.Entity) fzSpec {
			born = h.nextSpawns(1)[0]

			return fzSpec{pre: []fzOp{
				fzDestroy(e[1]), fzSpawn(), fzSetA(born, 3),
				// A write to a destroyed entity is dropped, whether or not it had a row.
				fzSetA(e[1], 5), fzSetB(e[1], 5),
				fzDestroy(e[3]), fzSetA(e[3], 1),
			}}
		})

		assert.Equal(t, []cardinal.Entity{e[1]}, changeOf(res, "fz.fzA").Deleted)
		assert.Equal(t, []cardinal.Entity{e[1], e[3]}, changeOf(res, "fz.fzB").Deleted)
		assert.Equal(t, []cardinal.Entity{born}, rowEntities(changeOf(res, "fz.fzA").Inserted))
		assert.Equal(t, []cardinal.Entity{e[1], e[3]}, res.Changes.Destroyed)
		assert.Equal(t, []cardinal.Entity{born}, res.Changes.Spawned)
	})

	t.Run("a rejected command leaves no trace", func(t *testing.T) {
		t.Parallel()

		res, e := run(t, func(_ *fzHarness, e []cardinal.Entity) fzSpec {
			return fzSpec{
				// Before Each: a pointer taken and not yet written through, and two rows written.
				pre: []fzOp{fzTakeA(0, e[1]), fzSetA(e[7], 70), fzSetA(e[10], 100)},
				cmds: []fzCmdSpec{
					fzReject(
						fzWriteA(0, 5), fzSetA(e[2], 6), fzSetA(e[0], 6), fzDeleteA(e[4]), fzDestroy(e[5]), fzSpawn(),
						fzEmit(e[1], 1), fzSignal(2), fzStateSet(3), fzUrgentA(e[1]), fzMutB(e[7], 4),
						// Rows written before Each go back to what they held when the command began.
						fzTakeA(1, e[7]), fzWriteA(1, 71), fzSetA(e[10], 101),
					),
					fzOutcome(outcomeError, fzWriteA(0, 6), fzWriteA(1, 72), fzDestroy(e[8])),
					fzAccept(fzWriteA(0, 9)),
				},
			}
		})

		a := changeOf(res, "fz.fzA")
		require.Equal(t, []cardinal.Entity{e[1], e[7], e[10]}, sortedEntities(a.Updated),
			"the accepted command's write and the two made before Each")

		for _, row := range a.Updated {
			want := map[cardinal.Entity]int64{e[1]: 9, e[7]: 70, e[10]: 100}[row.Entity]
			assert.Equal(t, want, (*fzA)(row.Ptr).V, "%s", row.Entity)
		}

		assert.Empty(t, a.Inserted)
		assert.Empty(t, a.Deleted)
		assert.Empty(t, a.Urgent)
		assert.Len(t, res.Changes.Tables, 1)
		assert.Empty(t, res.Changes.Singletons)
		assert.Empty(t, res.Changes.Events)
		assert.Empty(t, res.Changes.Spawned)
		assert.Empty(t, res.Changes.Destroyed)

		codes := make([]cardinal.ReplyCode, len(res.Replies))
		for i, reply := range res.Replies {
			codes[i] = reply.Code
		}

		assert.Equal(t, []cardinal.ReplyCode{
			cardinal.CodeOK, cardinal.CodeRejected, cardinal.CodeInternal, cardinal.CodeOK,
		}, codes)
		assert.Equal(t, "fuzz says no", res.Replies[1].Message)
		assert.Equal(t, "internal error", res.Replies[2].Message)
	})

	t.Run("a command its system never reaches leaves no trace", func(t *testing.T) {
		t.Parallel()

		res, e := run(t, func(_ *fzHarness, e []cardinal.Entity) fzSpec {
			return fzSpec{
				skipEach: true,
				cmds:     []fzCmdSpec{fzAccept(fzSetA(e[1], 5), fzDestroy(e[2])), fzAccept(fzSpawn())},
			}
		})

		assert.Empty(t, res.Changes.Tables)
		assert.Empty(t, res.Changes.Destroyed)
		require.Len(t, res.Replies, 3)
		assert.Equal(t, cardinal.CodeUnhandled, res.Replies[1].Code)
		assert.Equal(t, cardinal.CodeUnhandled, res.Replies[2].Code)
		require.ErrorIs(t, res.Replies[2].Err, cardinal.ErrUnhandled)

		_ = e
	})

	t.Run("events, singletons and urgent marks", func(t *testing.T) {
		t.Parallel()

		res, e := run(t, func(_ *fzHarness, e []cardinal.Entity) fzSpec {
			return fzSpec{
				pre:   []fzOp{fzEmit(e[1], 1), fzUrgentA(e[1]), fzUrgentA(e[2]), fzDeleteA(e[2]), fzUrgentA(e[0])},
				cmds:  []fzCmdSpec{fzAccept(fzEmit(e[2], 2), fzStateSet(4)), fzReject(fzEmit(e[3], 99))},
				post:  []fzOp{fzEmit(e[3], 3), fzSignal(6)},
				cmds2: []fzCmdSpec{fzAccept(fzEmit(e[4], 4), fzSignal(7))},
			}
		})

		// In schedule order, then emission order; the rejected command's event is gone.
		assert.Equal(t, []fzEv{{V: 1, E: e[1]}, {V: 2, E: e[2]}, {V: 3, E: e[3]}, {V: 4, E: e[4]}},
			cardinal.EventsOf[fzEv](res.Changes))
		require.Len(t, res.Changes.Events, 1)
		assert.Equal(t, "fz.fzEv", res.Changes.Events[0].Name)
		assert.Equal(t, 4, res.Changes.Events[0].Count)
		assert.Equal(t, fzEv{V: 3, E: e[3]}, *(*fzEv)(res.Changes.Events[0].At(2)))
		assert.Equal(t, e[3], res.Changes.Events[0].Entry.About(res.Changes.Events[0].At(2)))

		// fzState was written; fzSigLog holds the two signals the sink received.
		assert.Equal(t, []string{"fz.fzState", "fz.fzSigLog"}, changedSingletons(res))

		// An urgent mark on an unchanged row is reported on its own. One on a row that was then
		// deleted, or on an entity with no row, is not.
		a := changeOf(res, "fz.fzA")
		assert.Equal(t, []cardinal.Entity{e[1]}, a.Urgent)
		assert.Empty(t, a.Updated)
		assert.Equal(t, []cardinal.Entity{e[2]}, a.Deleted)
	})
}

type floatComp struct{ F float64 }

// roughComp says two values are equal when they round to the same whole number. The core does
// not ask it: a type's own Equal decides nothing about what a tick reports.
type roughComp struct{ F float64 }

func (r roughComp) Equal(o roughComp) bool { return math.Round(r.F) == math.Round(o.F) }

type floatCmd struct {
	Target cardinal.Entity
	Bits   uint64
}

type floatSystem struct {
	Cmds  cardinal.Cmds[floatCmd]
	Float cardinal.Write[floatComp]
	Rough cardinal.Write[roughComp]
}

func (s floatSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[floatCmd]) error {
		v := math.Float64frombits(c.Body.Bits)
		s.Float.Set(c.Body.Target, floatComp{F: v})
		s.Rough.Set(c.Body.Target, roughComp{F: v})

		return nil
	})
}

// TestDirtyRuleIsBitwise: rows are compared as the wire would carry them, which is by their
// bits with every NaN as one value. Writing a NaN over a NaN is no change, whatever their payloads;
// writing -0 over +0 is one. A component's own Equal method is not consulted: what is reported and
// what the digest covers are the same thing.
func TestDirtyRuleIsBitwise(t *testing.T) {
	t.Parallel()

	mod := cardinal.Module("m",
		cardinal.Component[floatComp](),
		cardinal.Component[roughComp](),
		cardinal.Command[floatCmd](),
		cardinal.System[floatSystem](),
	)

	w := cardinaltest.New(t, mod)
	alice := w.Player("alice")
	e := w.Spawn(alice, floatComp{F: math.NaN()}, roughComp{F: 1})

	write := func(v float64) cardinal.ChangeSet {
		w.Send(alice, floatCmd{Target: e, Bits: math.Float64bits(v)})
		w.Tick()

		return w.Changes()
	}

	names := func(cs cardinal.ChangeSet) []string {
		var out []string
		for _, change := range cs.Tables {
			out = append(out, change.Name)
		}

		return out
	}

	both := []string{"m.floatComp", "m.roughComp"}

	// The same NaN over a NaN: floatComp did not change. roughComp went from 1 to NaN.
	assert.Equal(t, []string{"m.roughComp"}, names(write(math.NaN())))

	// A NaN with another payload, a NaN with its sign set, a signalling NaN: all the same value
	// as the NaN in the row, so nothing changed.
	for _, bits := range []uint64{
		math.Float64bits(math.NaN()) ^ 2, math.Float64bits(math.NaN()) | 1<<63, 0x7ff4000000000000,
	} {
		otherNaN := math.Float64frombits(bits)
		require.True(t, math.IsNaN(otherNaN))
		assert.Empty(t, names(write(otherNaN)), "%016x", bits)
	}

	assert.Equal(t, both, names(write(0)))

	// -0 over +0: equal to ==, different on the wire. roughComp's own Equal calls them the same,
	// and it is reported all the same.
	assert.Equal(t, both, names(write(math.Copysign(0, -1))))

	// 0.2 over -0 rounds to the same whole number: reported.
	assert.Equal(t, both, names(write(0.2)))

	got, _ := cardinaltest.Get[roughComp](w, e)
	assert.InDelta(t, 0.2, got.F, 0)

	assert.Equal(t, both, names(write(0.9)))

	// The same value again is no change.
	assert.Empty(t, names(write(0.9)))
}

// TestNaNsAreOneValueInTheDigest: two shards that hold a NaN in the same field, with the bits each
// CPU architecture computes, have the same digest. So does a shard before and after a snapshot
// round trip in which the encoder wrote one canonical NaN.
func TestNaNsAreOneValueInTheDigest(t *testing.T) {
	t.Parallel()

	build := func(bits uint64) *cardinal.Shard {
		s, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("m",
			cardinal.Component[floatComp](),
			cardinal.Component[roughComp](),
			cardinal.Command[floatCmd](),
			cardinal.System[floatSystem](),
		))
		require.NoError(t, err)

		_, err = s.Spawn("alice", floatComp{F: math.Float64frombits(bits)})
		require.NoError(t, err)

		return s
	}

	amd64, arm64 := build(0xfff8000000000000), build(0x7ff8000000000000)
	assert.Equal(t, amd64.Digest(), arm64.Digest())
	assert.Equal(t, amd64.Digest(), build(0x7ff0000000000001).Digest(), "a signalling NaN")

	assert.NotEqual(t, amd64.Digest(), build(math.Float64bits(math.Inf(1))).Digest(), "an infinity is not a NaN")
	assert.NotEqual(t, amd64.Digest(), build(math.Float64bits(math.Inf(-1))).Digest())
	assert.NotEqual(t, build(0).Digest(), build(1<<63).Digest(), "-0 is not +0")

	for _, s := range []*cardinal.Shard{amd64, arm64} {
		assert.Equal(t, s.RecomputeDigest(), s.Digest())
	}
}
