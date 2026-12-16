package world_test

import (
	"math/rand/v2"
	"testing"

	"github.com/argus-labs/world-engine/world"
)

// FuzzShardVsModel checks the shard against the reference model in fuzz_model_test.go. The fuzz input
// is decoded into a starting population and a run of ticks. A tick is made of operations: spawn
// under one of three owners, spawn as a child, destroy with the whole subtree, set, write through
// a Mut pointer (taken before Each, inside a command, or in an earlier command), delete, signal,
// emit, singleton writes, urgent marks, queue pushes, queue drains that take none, some or all of
// what is queued, posts to two outboxes, and a reset of the run. They run before Each, inside
// commands that are accepted, rejected, fail internally or are never reached, after Each, and in a
// second command system. Any of them may panic. A tick may also carry acknowledgements: of a
// message an outbox holds, of one already acknowledged, of one the same tick posts, of one that
// never existed, and from a sender that is not the host. Inputs go in by value and as pointers.
// Between ticks the state is edited from outside.
//
// An input whose first byte has bits 4 and 5 clear uses the outbox operations; any other decodes
// exactly as it did before they existed, so the inputs recorded in testdata keep their meaning.
// One whose first byte has bit 7 set and bit 6 clear also draws Write.Update operations (see
// updateMode); a first byte such as 0x80 selects both.
//
// After every tick it requires that:
//   - the state equals the model: entity slots with parents and spawn numbers, free-list order,
//     rows in dense order, singletons, queues, outboxes with every message's ID and destination,
//     and the children and owner lists;
//   - the ChangeSet equals the model's diff across the tick, a reset tick's included: what it
//     lists as posted is the tick's posts numbered from 0 with no gap, and what it lists as
//     acknowledged is what left the outboxes;
//   - a second shard fed the same inputs has the same digest;
//   - the incremental digest equals one computed from scratch;
//   - every reply is the one the model expects;
//   - a rejected or unreached command leaves no trace, and an aborted tick leaves the state, the
//     tick number and the digest as they were: neither posts a message, uses up an ID or
//     acknowledges anything;
//   - a reset leaves what a new shard holds plus the PerWorld state and the outboxes, and the next
//     tick starts with the Init system.
//
// Inside the tick, after every operation, the system checks what it reads against the model: the
// row, the tables' lengths and iteration order, the entity's parent, children and owner, the rows
// of its children and of its parent's children through Of, everything its owner owns, and the rows
// Removed yields with the values they last held.
func FuzzShardVsModel(f *testing.F) {
	for _, seed := range fuzzSeeds() {
		f.Add(seed)
	}

	for _, seed := range fuzzOutboxSeeds() {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		runShardVsModel(t, data)
	})
}

// fuzzSeeds returns a fixed set of pseudo-random inputs, so a plain go test already covers a
// broad mix of operations.
func fuzzSeeds() [][]byte {
	rng := rand.New(rand.NewPCG(1, 2))
	seeds := make([][]byte, 48)

	for i := range seeds {
		seed := make([]byte, 64+rng.IntN(448))
		for j := range seed {
			seed[j] = byte(rng.Uint32())
		}

		seeds[i] = seed
	}

	return seeds
}

// TestShardVsModelRandom runs the fuzz harness over more pseudo-random inputs than the seed corpus
// holds.
func TestShardVsModelRandom(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(7, 11))
	rounds := 400

	if testing.Short() {
		rounds = 40
	}

	for range rounds {
		data := make([]byte, 32+rng.IntN(480))
		for j := range data {
			data[j] = byte(rng.Uint32())
		}

		runShardVsModel(t, data)
	}
}

// TestShardVsModelScopedUpdate runs the fuzz harness over pseudo-random inputs in update mode:
// Write.Update among the operations, inside commands that are accepted, rejected or panic, beside
// Mut pointers held across commands, in the second command system, and nested.
func TestShardVsModelScopedUpdate(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(13, 17))
	rounds := 400

	if testing.Short() {
		rounds = 40
	}

	for range rounds {
		data := make([]byte, 32+rng.IntN(480))
		for j := range data {
			data[j] = byte(rng.Uint32())
		}

		data[0] = data[0]&^0xc0 | 0x80

		runShardVsModel(t, data)
	}
}

// fuzzOutboxSeeds returns pseudo-random inputs that all use the outbox operations: see outboxMode.
func fuzzOutboxSeeds() [][]byte {
	rng := rand.New(rand.NewPCG(3, 5))
	seeds := make([][]byte, 32)

	for i := range seeds {
		seeds[i] = outboxInput(rng, 64+rng.IntN(448))
	}

	return seeds
}

// outboxInput returns n pseudo-random bytes whose first puts the input in outbox mode.
func outboxInput(rng *rand.Rand, n int) []byte {
	data := make([]byte, n)
	for j := range data {
		data[j] = byte(rng.Uint32())
	}

	data[0] &^= 0x30

	return data
}

// TestShardVsModelOutbox runs the fuzz harness over pseudo-random inputs that all post and
// acknowledge. One input in four of TestShardVsModelRandom does; here every one does.
func TestShardVsModelOutbox(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(13, 17))
	rounds := 400

	if testing.Short() {
		rounds = 40
	}

	for range rounds {
		runShardVsModel(t, outboxInput(rng, 32+rng.IntN(480)))
	}
}

// runShardVsModel decodes data into a starting population and up to 24 ticks, and runs them.
func runShardVsModel(t *testing.T, data []byte) {
	t.Helper()

	runShardVsModelWith(t, data, world.Options{})
}

// runShardVsModelWith is runShardVsModel with the first shard built under opts, and returns that
// shard.
func runShardVsModelWith(t *testing.T, data []byte, opts world.Options) *world.World {
	t.Helper()

	h := newFzHarnessWith(t, data, opts)
	h.families = true

	first := h.d.r.byte()
	h.d.updates = updateMode(first)
	h.d.outbox = outboxMode(first)
	h.prefill(t, [...]int{0, 5, 24, 70}[first&3])

	for range 24 {
		if !h.d.r.more() {
			break
		}

		h.setupEdits(t)

		step := h.d.tick()
		_, _ = h.run(t, step, h.d.r.byte()%4 == 0)
	}

	h.finish(t)

	return h.first
}
