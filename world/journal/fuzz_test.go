package journal_test

import (
	"context"
	"encoding/binary"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
)

// The fuzz targets hand a recovery storage that no journal wrote. Whatever the bytes, Recover
// returns: with an error, or with a shard whose state is consistent. It does not panic, and it
// does not trust a length it has not checked.

// fuzzCorpus is a real run's storage, which the fuzz targets take apart: the bytes of its first
// snapshot, the header of its first segment, and the frames of all its segments.
type fuzzCorpus struct {
	snapshot []byte
	header   []byte
	// segments holds each segment's bytes, and payloads each segment's payloads after its header.
	segments [][]byte
	payloads [][][]byte
}

var fuzzCorpusOnce = sync.OnceValues(func() (*fuzzCorpus, error) {
	ctx := context.Background()
	storage := journal.NewMemStorage()

	l, err := buildLab(labConfig{})
	if err != nil {
		return nil, err
	}

	j, err := journal.Open(storage, l.options())
	if err != nil {
		return nil, err
	}

	if _, err := j.Recover(l.shard); err != nil {
		return nil, err
	}

	driver, err := journal.NewDriver(j, l.shard)
	if err != nil {
		return nil, err
	}

	r := rand.New(rand.NewPCG(21, 12))

	for tick := 1; tick <= 3*labEvery; tick++ {
		inputs := labInputs(r, labMix{poison: 150, whistle: 60}, l.shard.TickNum()+1)

		_, err := driver.Tick(inputs...)
		if err != nil {
			return nil, err
		}

		if tick%11 == 0 {
			if err := driver.Snapshot(); err != nil {
				return nil, err
			}
		}

		// Keep every snapshot boundary in the seed corpus. Without a
		// flush, the writer can merge superseded cuts, so different fuzz
		// workers would see different segments for the same seed number.
		if err := j.Sync(ctx); err != nil {
			return nil, err
		}
	}

	corpus := &fuzzCorpus{}

	if corpus.snapshot, err = storage.ReadSnapshot(ctx, 0); err != nil {
		return nil, err
	}

	ids, err := storage.Segments(ctx)
	if err != nil {
		return nil, err
	}

	for _, id := range ids {
		data, err := storage.ReadSegment(ctx, id)
		if err != nil {
			return nil, err
		}

		payloads := journal.Payloads(data)
		if corpus.header == nil {
			corpus.header = journal.Frame(payloads[0])
		}

		corpus.segments = append(corpus.segments, data)
		corpus.payloads = append(corpus.payloads, payloads[1:])
	}

	return corpus, j.Close(ctx)
})

// packPayloads writes payloads as one byte string: each as its length and its bytes.
func packPayloads(payloads [][]byte) []byte {
	var out []byte

	for _, payload := range payloads {
		out = binary.AppendUvarint(out, uint64(len(payload)))
		out = append(out, payload...)
	}

	return out
}

// framePayloads reads what packPayloads wrote, forgiving anything, and returns each payload in a
// frame whose checksum holds: what a fuzzer would almost never arrive at by mutating bytes.
func framePayloads(packed []byte) []byte {
	var out []byte

	for len(packed) > 0 {
		n, used := binary.Uvarint(packed)
		if used <= 0 {
			break
		}

		packed = packed[used:]
		n = min(n, uint64(len(packed)))

		if n > 0 {
			out = append(out, journal.Frame(packed[:n])...)
		}

		packed = packed[n:]
	}

	return out
}

// fuzzRecover recovers a lab from a storage and checks what comes back.
func fuzzRecover(t *testing.T, storage *journal.MemStorage) {
	t.Helper()

	l := newLab(t)

	j, err := journal.Open(storage, l.options())
	require.NoError(t, err)

	// Range reads the same bytes first, and returns too: with an error, or with a range that has
	// a tick in it.
	if first, last, err := j.Range(testContext(t)); err == nil {
		require.Positive(t, first)
		require.LessOrEqual(t, first, last)
	}

	if _, err := j.Recover(l.shard); err != nil {
		// A recovery that failed part way may have started the writer.
		_ = j.Close(testContext(t))

		return
	}

	require.Equal(t, l.shard.Digest(), l.shard.RecomputeDigest())

	// A recovered journal can be driven.
	driver, err := journal.NewDriver(j, l.shard)
	require.NoError(t, err)

	if _, err := driver.Tick(); err != nil {
		require.ErrorIs(t, err, world.ErrShardHalted)
	}

	require.NoError(t, j.Close(testContext(t)))
}

// FuzzRecoverFrames recovers from a log whose frames are sound and whose entries are anything:
// records out of order, markers for ticks that never ran, inputs that do not decode.
func FuzzRecoverFrames(f *testing.F) {
	corpus, err := fuzzCorpusOnce()
	require.NoError(f, err)

	for _, payloads := range corpus.payloads {
		f.Add(packPayloads(payloads))
	}

	f.Add([]byte{})
	f.Add([]byte{1, 2})
	f.Add([]byte{3, 2, 1, 0})

	f.Fuzz(func(t *testing.T, packed []byte) {
		ctx := context.Background()
		storage := journal.NewMemStorage()

		require.NoError(t, storage.WriteSnapshot(ctx, 0, corpus.snapshot))
		require.NoError(t, storage.AppendSegment(ctx, 1, corpus.header))
		require.NoError(t, storage.AppendSegment(ctx, 1, framePayloads(packed)))

		fuzzRecover(t, storage)
	})
}

// FuzzRecoverBytes recovers from segments that are any bytes at all, alone and after a sound
// segment.
func FuzzRecoverBytes(f *testing.F) {
	corpus, err := fuzzCorpusOnce()
	require.NoError(f, err)

	for _, segment := range corpus.segments {
		f.Add(segment)
	}

	f.Add([]byte{})
	f.Add(corpus.header)
	f.Add(corpus.header[:len(corpus.header)-1])

	f.Fuzz(func(t *testing.T, data []byte) {
		ctx := context.Background()

		alone := journal.NewMemStorage()
		require.NoError(t, alone.WriteSnapshot(ctx, 0, corpus.snapshot))
		require.NoError(t, alone.AppendSegment(ctx, 1, data))
		fuzzRecover(t, alone)

		after := journal.NewMemStorage()
		require.NoError(t, after.WriteSnapshot(ctx, 0, corpus.snapshot))
		require.NoError(t, after.AppendSegment(ctx, 1, corpus.segments[0]))
		require.NoError(t, after.AppendSegment(ctx, 2, data))
		fuzzRecover(t, after)
	})
}

// FuzzRecoverSnapshot recovers from a snapshot whose checksum holds and whose contents are
// anything: the envelope's fields, the lock text, the state.
func FuzzRecoverSnapshot(f *testing.F) {
	corpus, err := fuzzCorpusOnce()
	require.NoError(f, err)

	body := corpus.snapshot[:len(corpus.snapshot)-journal.SnapshotChecksumLen]

	f.Add(body)
	f.Add(body[:len(body)/2])
	f.Add([]byte("CJS1"))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		ctx := context.Background()

		// The snapshot alone, and the snapshot as the newest of two with a log beside it.
		alone := journal.NewMemStorage()
		require.NoError(t, alone.WriteSnapshot(ctx, 0, journal.Seal(data)))
		fuzzRecover(t, alone)

		newest := journal.NewMemStorage()
		require.NoError(t, newest.WriteSnapshot(ctx, 0, corpus.snapshot))
		require.NoError(t, newest.WriteSnapshot(ctx, labEvery, journal.Seal(data)))

		for i, segment := range corpus.segments {
			require.NoError(t, newest.AppendSegment(ctx, uint64(i+1), segment))
		}

		fuzzRecover(t, newest)

		// Unsealed, it is a snapshot whose checksum does not hold.
		broken := journal.NewMemStorage()
		require.NoError(t, broken.WriteSnapshot(ctx, 0, data))
		fuzzRecover(t, broken)
	})
}
