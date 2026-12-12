package cardinal

import (
	"math/big"
	"math/bits"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestQueuePolynomialArithmetic checks the queue digest's arithmetic modulo 2^61-1 against
// math/big, and that a pop undoes what the push of the same item at the front contributed.
func TestQueuePolynomialArithmetic(t *testing.T) {
	t.Parallel()

	prime := new(big.Int).SetUint64(queuePrime)
	require.True(t, prime.ProbablyPrime(32))
	require.Less(t, queueRadix, queuePrime)
	require.Equal(t, uint64(1), mulPrime(queueRadix, queueRadixInv), "the inverse of the radix")

	rng := rand.New(rand.NewPCG(61, 1))

	edges := []uint64{0, 1, 2, queuePrime - 1, queuePrime - 2, 1 << 60, 1<<60 + 1}

	pick := func() uint64 {
		if rng.IntN(4) == 0 {
			return edges[rng.IntN(len(edges))]
		}

		return rng.Uint64N(queuePrime)
	}

	for range 20_000 {
		a, b := pick(), pick()

		want := new(big.Int).Mul(new(big.Int).SetUint64(a), new(big.Int).SetUint64(b))
		require.Equal(t, want.Mod(want, prime).Uint64(), mulPrime(a, b), "%d * %d", a, b)

		x := rng.Uint64()
		if rng.IntN(4) == 0 {
			x = ^uint64(0) - rng.Uint64N(4)
		}

		reduced := new(big.Int).SetUint64(x)
		require.Equal(t, reduced.Mod(reduced, prime).Uint64(), reducePrime(x), "%d", x)
	}

	// A queue of terms, pushed one by one, then popped from the front one by one: after every pop
	// the polynomial is the one of the items still queued, built from nothing.
	terms := make([]uint64, 200)
	for i := range terms {
		terms[i] = pick()
	}

	build := func(terms []uint64) (uint64, uint64) {
		hash, pow := uint64(0), uint64(1)
		for _, term := range terms {
			hash, pow = queuePush(hash, pow, term)
		}

		return hash, pow
	}

	hash, pow := build(terms)

	for i, term := range terms {
		hash, pow = queuePop(hash, pow, term)

		wantHash, wantPow := build(terms[i+1:])
		require.Equal(t, wantHash, hash, "after %d pops", i+1)
		require.Equal(t, wantPow, pow, "after %d pops", i+1)
	}

	require.Zero(t, hash)
	require.Equal(t, uint64(1), pow)
}

// TestQueuePolynomialHasNoOrderCollision: the two orders of the same items that collide for every
// radix when a polynomial is taken modulo 2^64 do not collide here. The orders are the Thue-Morse
// pattern over two items and its complement.
func TestQueuePolynomialHasNoOrderCollision(t *testing.T) {
	t.Parallel()

	const (
		n    = 1 << 12
		a, b = uint64(0x1234567), uint64(0x7654321)
	)

	var (
		prime, primeFlipped uint64
		wrap, wrapFlipped   uint64
	)

	pow := uint64(1)

	for i := range n {
		term, flipped := a, b
		if bits.OnesCount(uint(i))&1 == 1 {
			term, flipped = b, a
		}

		prime, _ = queuePush(prime, pow, term)
		primeFlipped, _ = queuePush(primeFlipped, pow, flipped)

		// The same polynomial modulo 2^64, which is what the queue must not use.
		wrap = wrap*hashK1 + term
		wrapFlipped = wrapFlipped*hashK1 + flipped
	}

	require.Equal(t, wrap, wrapFlipped, "modulo 2^64 the two orders collide: the case this test is about")
	assert.NotEqual(t, prime, primeFlipped)
}
