package snapshot_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/snapshot"
)

func TestWriterSubmitConcurrentShutdown(t *testing.T) {
	for _, abort := range []bool{false, true} {
		name := "Close"
		if abort {
			name = "Abort"
		}

		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			// Reuse the directory to keep the stress test cheap. Each writer is fully
			// stopped before the next iteration; no sleeps or disk timing are needed.
			for range 500 {
				writer := snapshot.NewWriter(dir, nil)
				start := make(chan struct{})

				var wg sync.WaitGroup

				for range 8 {
					wg.Go(func() {
						<-start
						assert.NoError(t, writer.Submit(1, []byte("snapshot")))
					})
				}

				wg.Go(func() {
					<-start

					if abort {
						writer.Abort()
					} else {
						assert.NoError(t, writer.Close(t.Context()))
					}
				})
				close(start)
				wg.Wait()
			}
		})
	}
}

func TestWriterCloseDrainsAndIgnoresSubsequentSubmit(t *testing.T) {
	dir := t.TempDir()
	writer := snapshot.NewWriter(dir, nil)
	require.NoError(t, writer.Submit(1, []byte("first")))
	require.NoError(t, writer.Submit(2, []byte("latest")))
	require.NoError(t, writer.Close(t.Context()))
	require.NoError(t, writer.Submit(3, []byte("ignored")))
	require.NoError(t, writer.Close(t.Context()))

	data, err := os.ReadFile(filepath.Join(dir, snapshot.LatestFilename))
	require.NoError(t, err)
	assert.Equal(t, "latest", string(data))
	assert.Equal(t, world.TickNum(2), writer.DurableTick())
}

func TestWriterAbortIgnoresSubsequentSubmit(t *testing.T) {
	dir := t.TempDir()
	writer := snapshot.NewWriter(dir, nil)
	writer.Abort()
	require.NoError(t, writer.Submit(1, []byte("ignored")))
	writer.Abort()
	require.NoError(t, writer.Close(context.Background()))

	_, err := os.Stat(filepath.Join(dir, snapshot.LatestFilename))
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Equal(t, world.TickNum(0), writer.DurableTick())
}
