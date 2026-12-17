package testutil

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/internal/assert"
	"github.com/stretchr/testify/require"
)

var Seed uint64 //nolint:gochecknoglobals // intentionally global for test reproducibility

func init() { //nolint:gochecknoinits // intentionally using init to set seed
	Seed = uint64(time.Now().UnixNano())

	if envSeed := os.Getenv("TEST_SEED"); envSeed != "" {
		Seed = parseSeed(envSeed)
	}
}

func parseSeed(raw string) uint64 {
	parsed, err := strconv.ParseUint(raw, 0, 64)
	if err != nil {
		panic(fmt.Sprintf("testutil: invalid TEST_SEED %q: %v", raw, err))
	}

	return parsed
}

func NewRand(t *testing.T) *rand.Rand {
	t.Helper()
	t.Logf("to reproduce: TEST_SEED=0x%x", Seed)
	// We derive a unique seed for each test by XOR-ing the global seed with a hash of the test name.
	//
	// This prevents parallel tests from generating the same random values, which can happen if NewRand
	// is called at the same time from different goroutines.
	//
	// That normally isn’t a problem if tests are fully isolated. However, our NATS tests share a single
	// test NATS server. If multiple parallel tests call RandServiceAddress with the same seed, they may
	// generate the same service address. Since each test expects to exclusively own its address, this
	// collision can cause the tests to fail.
	h := fnv.New64a()
	_, err := h.Write([]byte(t.Name()))
	require.NoError(t, err)

	perTest := h.Sum64()

	return rand.New(rand.NewPCG(Seed^perTest, Seed^(perTest<<1))) //nolint:gosec // weak RNG is fine for tests
}

// RandMapKey returns a random key from a map. Panics if the map is empty. It returns the n-th smallest
// key for a random n, not the n-th key in map iteration order, so the same seed picks the same key.
func RandMapKey[K cmp.Ordered, V any](r *rand.Rand, m map[K]V) K {
	keys := slices.Collect(maps.Keys(m))
	return nthSmallest(keys, r.IntN(len(keys)))
}

// nthSmallest returns the n-th smallest (0-based) of keys in [cmp.Compare] order, which puts NaNs
// first, and reorders keys.
// It is a quickselect, so model-fuzz tests that draw from maps of thousands of keys every operation
// avoid a full sort per draw. Pivots come from positions, not a random source, so the caller's random
// stream does not depend on map iteration order.
func nthSmallest[K cmp.Ordered](keys []K, n int) K {
	lo, hi := 0, len(keys)-1
	for lo < hi {
		pivot := keys[lo+(hi-lo)/2]

		i, j := lo, hi
		for i <= j {
			for cmp.Less(keys[i], pivot) {
				i++
			}

			for cmp.Less(pivot, keys[j]) {
				j--
			}

			if i <= j {
				keys[i], keys[j] = keys[j], keys[i]
				i++
				j--
			}
		}

		switch {
		case n <= j:
			hi = j
		case n >= i:
			lo = i
		default:
			return keys[n]
		}
	}

	return keys[lo]
}

// OpWeights maps operation names to their weights.
type OpWeights = map[string]uint64

// RandOpWeights randomly selects a subset of operations and assigns random weights (1-100) to each.
// At minimum 1 operation is enabled, at most all operations are enabled.
func RandOpWeights(r *rand.Rand, ops []string) OpWeights {
	assert.That(len(ops) > 0, "you need multiple operations to randomize")

	// Randomly select how many operations to enable (1 to len(ops)).
	numEnabled := 1 + r.IntN(len(ops))

	// Shuffle and take the first numEnabled operations.
	shuffled := slices.Clone(ops)
	r.Shuffle(len(shuffled), func(i, j int) {
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	})

	weights := make(map[string]uint64, numEnabled)
	for i := range numEnabled {
		weights[shuffled[i]] = 1 + r.Uint64N(100)
	}

	return weights
}

// RandWeightedOp returns a random operation from a map, using each op's value as its weight. It walks
// the ops in sorted order, not map iteration order, so the same seed picks the same sequence.
func RandWeightedOp(r *rand.Rand, ops OpWeights) string {
	names := slices.Sorted(maps.Keys(ops))

	var total uint64
	for _, op := range names {
		total += ops[op]
	}

	if total == 0 {
		panic("testutil: RandWeightedOp requires at least one operation with positive weight")
	}

	pick := r.Uint64N(total)
	for _, op := range names {
		if pick < ops[op] {
			return op
		}

		pick -= ops[op]
	}

	panic("unreachable")
}

// RandBool returns a random boolean.
func RandBool(r *rand.Rand) bool {
	return r.Uint64N(2) == 0
}

// RandString generates a random alphanumeric string of the given length.
func RandString(r *rand.Rand, length int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

	b := make([]byte, length)
	for i := range b {
		b[i] = chars[r.IntN(len(chars))]
	}

	return string(b)
}
