package cardinal_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// upRow is 64 bytes, the row size of the review measurement these tests pin (F11).
type upRow struct {
	Value   int64
	Padding [7]int64
}

type upCmd struct {
	Target cardinal.Entity
	// Twice writes the row a second time in the same command.
	Twice bool
	Fail  bool
}

// writeStyle is how a command writes its row.
type writeStyle uint8

const (
	styleMut    writeStyle = iota // a pointer from Mut, which lives until the system returns
	styleGetSet                   // Get, edit the copy, Set
	styleUpdate                   // Update, whose pointer dies with its callback
)

func (s writeStyle) String() string {
	return [...]string{"Mut", "GetSet", "Update"}[s]
}

// upSystem adds one to its command's row in the style it is configured with.
type upSystem struct {
	Cmds  cardinal.Cmds[upCmd]
	Rows  cardinal.Write[upRow]
	Style writeStyle
}

func (s upSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[upCmd]) error {
		writes := 1
		if c.Body.Twice {
			writes = 2
		}

		for range writes {
			if !s.add(c.Body.Target) {
				return errAllocMissing
			}
		}

		if c.Body.Fail {
			return errAllocRejected
		}

		return nil
	})
}

func (s upSystem) add(e cardinal.Entity) bool {
	switch s.Style {
	case styleMut:
		row := s.Rows.Mut(e)
		if row == nil {
			return false
		}

		row.Value++
	case styleGetSet:
		row, ok := s.Rows.Get(e)
		if !ok {
			return false
		}

		row.Value++
		s.Rows.Set(e, row)
	case styleUpdate:
		return s.Rows.Update(e, func(row *upRow) { row.Value++ })
	}

	return true
}

// upShard builds a shard whose command system writes in style, with n rows and one command per
// row.
func upShard(tb testing.TB, style writeStyle, n int) (*cardinal.Shard, []cardinal.Entity, []cardinal.Input) {
	tb.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("up",
		cardinal.Component[upRow](cardinal.Public),
		cardinal.Command[upCmd](),
		cardinal.System(upSystem{Style: style}),
	))
	require.NoError(tb, err)

	rows := make([]cardinal.Entity, n)
	inputs := make([]cardinal.Input, n)

	for i := range rows {
		rows[i], err = shard.Spawn("world", upRow{})
		require.NoError(tb, err)

		inputs[i] = cardinal.Input{Sender: cardinal.PlayerIdentity("lee"), Seq: uint64(i), Body: upCmd{Target: rows[i]}}
	}

	return shard, rows, inputs
}

// imagesPerTick ticks the shard twice with inputs and returns the row images the second tick saved:
// the first tick lets every buffer grow.
func imagesPerTick(t *testing.T, shard *cardinal.Shard, inputs []cardinal.Input) uint64 {
	t.Helper()

	in := cardinal.TickInput{Inputs: inputs}

	_, err := shard.Tick(in)
	require.NoError(t, err)

	before := cardinal.RowImages(shard)

	res, err := shard.Tick(in)
	require.NoError(t, err)

	for _, reply := range res.Replies {
		require.True(t, reply.OK(), "%+v", reply)
	}

	return cardinal.RowImages(shard) - before
}

// TestCommandLoopRowImages pins what a batch of commands, each writing a row no earlier command
// wrote, costs in rollback images. Update and Get/Set save each row once, when the command first
// writes it. A pointer from Mut outlives its command, so every later savepoint saves the row
// again: n commands save n + n(n-1)/2 images. Mut keeps that contract; the cost is documented on
// Write.Mut and in the package comment.
func TestCommandLoopRowImages(t *testing.T) {
	t.Parallel()

	for _, n := range []int{1, 16, 256} {
		quadratic := uint64(n + n*(n-1)/2)

		for style, want := range map[writeStyle]uint64{
			styleUpdate: uint64(n),
			styleGetSet: uint64(n),
			styleMut:    quadratic,
		} {
			t.Run(fmt.Sprintf("%s/%d", style, n), func(t *testing.T) {
				t.Parallel()

				shard, rows, inputs := upShard(t, style, n)

				assert.Equal(t, want, imagesPerTick(t, shard, inputs))

				for _, e := range rows {
					row, ok := cardinal.Get[upRow](shard, e)
					require.True(t, ok)
					require.Equal(t, int64(2), row.Value)
				}
			})
		}
	}
}

// TestUpdateTwiceInOneCommand: a second Update of the same row in the same command saves it again,
// as a second Set would, and a rejection still puts the row back to its value before the command.
func TestUpdateTwiceInOneCommand(t *testing.T) {
	t.Parallel()

	const n = 8

	shard, rows, inputs := upShard(t, styleUpdate, n)

	for i := range inputs {
		inputs[i].Body = upCmd{Target: rows[i], Twice: true, Fail: i%2 == 1}
	}

	in := cardinal.TickInput{Inputs: inputs}
	before := cardinal.RowImages(shard)

	res, err := shard.Tick(in)
	require.NoError(t, err)
	assert.Equal(t, uint64(2*n), cardinal.RowImages(shard)-before)

	for i, e := range rows {
		row, ok := cardinal.Get[upRow](shard, e)
		require.True(t, ok)

		if i%2 == 1 {
			assert.Equal(t, cardinal.CodeRejected, res.Replies[i].Code)
			assert.Zero(t, row.Value, "a rejected command left its row changed")
		} else {
			assert.True(t, res.Replies[i].OK())
			assert.Equal(t, int64(2), row.Value)
		}
	}

	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())
}

// TestCommandWriteStylesAgree: whichever way a command writes, the same batch, with some commands
// rejected and some naming a row that does not exist, leaves the same state, replies and digest.
func TestCommandWriteStylesAgree(t *testing.T) {
	t.Parallel()

	const n = 40

	var (
		digests [3]uint64
		replies [3][]cardinal.ReplyCode
	)

	for _, style := range []writeStyle{styleMut, styleGetSet, styleUpdate} {
		shard, rows, inputs := upShard(t, style, n)

		for i := range inputs {
			body := upCmd{Target: rows[i%(n/2)], Twice: i%3 == 0, Fail: i%4 == 1}
			if i%7 == 6 {
				body.Target = 0
			}

			inputs[i].Body = body
		}

		for range 3 {
			res, err := shard.Tick(cardinal.TickInput{Inputs: inputs})
			require.NoError(t, err)

			replies[style] = replies[style][:0]
			for _, reply := range res.Replies {
				replies[style] = append(replies[style], reply.Code)
			}
		}

		digests[style] = shard.Digest()
		require.Equal(t, shard.Digest(), shard.RecomputeDigest())
	}

	assert.Equal(t, digests[styleMut], digests[styleGetSet])
	assert.Equal(t, digests[styleMut], digests[styleUpdate])
	assert.Equal(t, replies[styleMut], replies[styleGetSet])
	assert.Equal(t, replies[styleMut], replies[styleUpdate])
	assert.Contains(t, replies[styleMut], cardinal.CodeRejected)
}

// eachInUpdate calls Each from inside an Update callback, which would let the callback's pointer
// live across savepoints that never saved its row.
type eachInUpdate struct {
	Cmds cardinal.Cmds[upCmd]
	Rows cardinal.Write[upRow]
}

func (s eachInUpdate) Run(cardinal.Tick) {
	if s.Cmds.Len() == 0 {
		return
	}

	for e := range s.Rows.All() {
		s.Rows.Update(e, func(row *upRow) {
			s.Cmds.Each(func(cardinal.Cmd[upCmd]) error {
				row.Value++

				return errAllocRejected
			})
		})
	}
}

// TestEachInsideUpdatePanics: Each refuses to run inside an Update callback, the tick aborts, and
// the shard runs on as if the tick had never run.
func TestEachInsideUpdatePanics(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("up",
		cardinal.Component[upRow](),
		cardinal.Command[upCmd](),
		cardinal.System[eachInUpdate](),
	))
	require.NoError(t, err)

	e, err := shard.Spawn("world", upRow{Value: 5})
	require.NoError(t, err)

	digest := shard.Digest()
	in := cardinal.TickInput{Inputs: []cardinal.Input{{Sender: cardinal.PlayerIdentity("lee"), Body: upCmd{Target: e}}}}

	for range 2 {
		_, err = shard.Tick(in)

		var abort *cardinal.AbortError

		require.ErrorAs(t, err, &abort)
		assert.Equal(t, "cardinal: Cmds.Each called inside Write.Update", abort.Panic)
		assert.Equal(t, digest, shard.Digest())

		row, _ := cardinal.Get[upRow](shard, e)
		assert.Equal(t, int64(5), row.Value)
	}

	// A tick without the command does not reach Each, and so commits.
	res, err := shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	assert.Equal(t, cardinal.TickNum(1), res.Tick)
}

// recoverInUpdate panics inside an Update callback, recovers, and then runs its commands.
type recoverInUpdate struct {
	Cmds cardinal.Cmds[upCmd]
	Rows cardinal.Write[upRow]
}

func (s recoverInUpdate) Run(cardinal.Tick) {
	for e := range s.Rows.All() {
		func() {
			defer func() { _ = recover() }()

			s.Rows.Update(e, func(*upRow) { panic("recovered by the system") })
		}()
	}

	s.Cmds.Each(func(c cardinal.Cmd[upCmd]) error {
		s.Rows.Update(c.Body.Target, func(row *upRow) { row.Value++ })

		return nil
	})
}

// TestEachAfterARecoveredPanicInUpdate: a panic the system recovers from inside an Update callback
// does not leave Each refused.
func TestEachAfterARecoveredPanicInUpdate(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("up",
		cardinal.Component[upRow](),
		cardinal.Command[upCmd](),
		cardinal.System[recoverInUpdate](),
	))
	require.NoError(t, err)

	e, err := shard.Spawn("world", upRow{})
	require.NoError(t, err)

	res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: cardinal.PlayerIdentity("lee"), Body: upCmd{Target: e}},
	}})
	require.NoError(t, err)
	require.True(t, res.Replies[0].OK())

	row, _ := cardinal.Get[upRow](shard, e)
	assert.Equal(t, int64(1), row.Value)
}

// TestUpdateOfAMissingRow: Update reports false and does not call its callback when the entity has
// no row: never had one, had it deleted this tick, or is not alive.
func TestUpdateOfAMissingRow(t *testing.T) {
	t.Parallel()

	shard, rows, inputs := upShard(t, styleUpdate, 3)

	require.NoError(t, cardinal.Delete[upRow](shard, rows[1]))
	shard.Destroy(rows[2])

	inputs[1].Body = upCmd{Target: rows[1]}
	inputs[2].Body = upCmd{Target: rows[2]}

	res, err := shard.Tick(cardinal.TickInput{Inputs: inputs})
	require.NoError(t, err)

	assert.True(t, res.Replies[0].OK())
	assert.Equal(t, cardinal.CodeRejected, res.Replies[1].Code)
	assert.Equal(t, cardinal.CodeRejected, res.Replies[2].Code)
}

// TestUpdateDoesNotAllocate: an Update whose callback captures the command and a local escapes
// nothing, so a command loop written with it keeps a steady-state tick allocation-free.
func TestUpdateDoesNotAllocate(t *testing.T) {
	skipWhenInstrumented(t)

	shard, _, inputs := upShard(t, styleUpdate, 64)
	in := cardinal.TickInput{Inputs: inputs}

	tick := func() {
		if _, err := shard.Tick(in); err != nil {
			t.Fatal(err)
		}
	}

	for range 4 {
		tick()
	}

	require.Zero(t, testing.AllocsPerRun(100, tick))
}

// BenchmarkCommandLoopWrites is the review's measurement (F11): one command per row, each adding
// one to a 64-byte row it alone writes. Mut grows with the square of the batch; Get/Set and Update
// grow linearly.
func BenchmarkCommandLoopWrites(b *testing.B) {
	for _, n := range []int{64, 256, 1024} {
		for _, style := range []writeStyle{styleGetSet, styleUpdate, styleMut} {
			b.Run(fmt.Sprintf("%d/%s", n, style), func(b *testing.B) {
				shard, _, inputs := upShard(b, style, n)
				in := cardinal.TickInput{Inputs: inputs}

				res, err := shard.Tick(in)
				require.NoError(b, err)
				require.True(b, res.Replies[0].OK())

				b.ReportAllocs()

				for b.Loop() {
					if _, err = shard.Tick(in); err != nil {
						b.Fatal(err)
					}
				}

				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/cmd")
			})
		}
	}
}

func fzUpdateA(e cardinal.Entity, v int64) fzOp      { return fzOp{Kind: opUpdateA, E: e, V: v} }
func fzUpdateB(e cardinal.Entity, v int64) fzOp      { return fzOp{Kind: opUpdateB, E: e, V: v} }
func fzUpdateNested(e cardinal.Entity, v int64) fzOp { return fzOp{Kind: opUpdateNested, E: e, V: v} }

// TestUpdateRollback runs hand-written ticks that write with Update through the fuzz harness, which
// checks the state, the ChangeSet, the replies and the digest against the reference model after
// every tick, and what the systems read after every operation. Each tick runs twice: once plainly,
// once after a run of it was undone by restoring a checkpoint.
//
// The core has no nested savepoints (Each inside Each panics); the nesting here is of Update
// callbacks, and of the scopes a row can be saved in: a Mut pointer held across commands, a second
// command system's savepoints, and the tick itself.
func TestUpdateRollback(t *testing.T) {
	t.Parallel()

	// In the prefilled population, e[i] has a fzA row unless i%3 == 0 and a fzB row unless
	// i%5 == 4: e[1], e[2], e[5], e[7] have both, e[3] only fzB, e[4] only fzA.
	for _, tc := range []struct {
		name string
		spec func(e, next []cardinal.Entity) fzSpec
	}{
		{
			name: "a rejected command in the middle of a batch",
			spec: func(e, _ []cardinal.Entity) fzSpec {
				return fzSpec{cmds: []fzCmdSpec{
					fzAccept(fzUpdateA(e[1], 10)),
					fzAccept(fzUpdateA(e[2], 20), fzUpdateB(e[2], 1)),
					fzReject(fzUpdateA(e[1], 99), fzUpdateA(e[5], 30), fzUpdateB(e[3], 2), fzUpdateNested(e[7], 5)),
					fzAccept(fzUpdateA(e[5], 31)),
					fzOutcome(outcomeError, fzUpdateA(e[2], 21), fzUpdateB(e[1], 3)),
				}}
			},
		},
		{
			name: "the same row twice",
			spec: func(e, _ []cardinal.Entity) fzSpec {
				return fzSpec{cmds: []fzCmdSpec{
					fzAccept(fzUpdateA(e[1], 1), fzUpdateA(e[1], 2), fzUpdateB(e[1], 1), fzUpdateB(e[1], 2)),
					fzReject(fzUpdateA(e[1], 3), fzUpdateA(e[1], 4), fzUpdateB(e[1], 3), fzUpdateB(e[1], 4)),
					fzAccept(fzUpdateA(e[1], 5)),
					fzReject(fzUpdateA(e[1], 6), fzSetA(e[1], 7), fzUpdateA(e[1], 8)),
				}}
			},
		},
		{
			name: "beside a Mut pointer held across commands",
			spec: func(e, _ []cardinal.Entity) fzSpec {
				return fzSpec{
					pre: []fzOp{fzTakeA(0, e[1]), fzWriteA(0, 7), fzUpdateA(e[2], 8)},
					cmds: []fzCmdSpec{
						fzReject(fzUpdateA(e[1], 8), fzWriteA(0, 9), fzUpdateA(e[2], 9)),
						fzAccept(fzWriteA(0, 10), fzUpdateA(e[1], 11), fzTakeA(1, e[2]), fzUpdateA(e[2], 12)),
						fzReject(fzUpdateA(e[1], 12), fzWriteA(0, 13), fzUpdateA(e[2], 13), fzWriteA(1, 14)),
					},
					post: []fzOp{fzUpdateA(e[1], 15), fzWriteA(1, 16)},
				}
			},
		},
		{
			name: "nested callbacks",
			spec: func(e, _ []cardinal.Entity) fzSpec {
				return fzSpec{cmds: []fzCmdSpec{
					fzAccept(fzUpdateNested(e[1], 3)),
					fzReject(fzUpdateNested(e[1], 4), fzUpdateNested(e[2], 5), fzUpdateNested(e[4], 6)),
					fzAccept(fzUpdateNested(e[4], 7), fzUpdateNested(e[3], 8)),
				}}
			},
		},
		{
			name: "a second command system over rows the first updated",
			spec: func(e, _ []cardinal.Entity) fzSpec {
				return fzSpec{
					cmds: []fzCmdSpec{fzAccept(fzUpdateA(e[1], 1), fzUpdateB(e[2], 1))},
					cmds2: []fzCmdSpec{
						fzReject(fzUpdateA(e[1], 2), fzUpdateB(e[2], 3)),
						fzAccept(fzUpdateNested(e[2], 4)),
						fzReject(fzTakeA(0, e[1]), fzUpdateA(e[1], 5), fzWriteA(0, 6), fzUpdateNested(e[2], 7)),
						fzAccept(fzUpdateA(e[1], 8)),
					},
				}
			},
		},
		{
			name: "rows deleted, destroyed and inserted in the tick",
			spec: func(e, next []cardinal.Entity) fzSpec {
				return fzSpec{
					pre: []fzOp{fzSpawn(), fzSetA(next[0], 1)},
					cmds: []fzCmdSpec{
						fzAccept(fzDeleteA(e[1]), fzUpdateA(e[1], 1)),
						fzReject(fzDestroy(e[2]), fzUpdateA(e[2], 3), fzUpdateA(next[0], 2)),
						fzAccept(fzUpdateA(e[2], 4), fzUpdateA(next[0], 5)),
						fzReject(fzSpawn(), fzSetA(next[1], 6), fzUpdateA(next[1], 7), fzUpdateNested(next[0], 8)),
						fzAccept(fzSetA(e[1], 9), fzUpdateA(e[1], 10)),
					},
				}
			},
		},
		{
			name: "a command that panics aborts the tick",
			spec: func(e, _ []cardinal.Entity) fzSpec {
				return fzSpec{
					cmds: []fzCmdSpec{
						fzAccept(fzUpdateA(e[1], 1), fzUpdateNested(e[2], 2)),
						fzOutcome(outcomePanic, fzUpdateA(e[5], 3), fzUpdateNested(e[1], 4)),
					},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newFzHarness(t, nil)
			e := h.prefill(t, 24)

			for _, replay := range []bool{false, true} {
				step := h.d.build(tc.spec(e, h.nextSpawns(2)))

				_, err := h.run(t, step, replay)
				if step.abort {
					require.ErrorIs(t, err, cardinal.ErrTickAborted)
				} else {
					require.NoError(t, err)
				}
			}

			h.finish(t)
		})
	}
}
