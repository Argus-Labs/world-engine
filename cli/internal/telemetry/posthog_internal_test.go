package telemetry

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/posthog/posthog-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureTimestampFilePath(t *testing.T) {
	t.Run("creates store directory with 0700 permissions", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		got, err := ensureTimestampFilePath()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, storeDirName, timestampFile), got)

		info, err := os.Stat(filepath.Join(home, storeDirName))
		require.NoError(t, err)
		assert.True(t, info.IsDir())

		if runtime.GOOS != "windows" {
			assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		}
	})

	t.Run("tightens existing 0755 store directory to 0700", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX directory permissions not enforced on Windows")
		}

		home := t.TempDir()
		t.Setenv("HOME", home)

		dir := filepath.Join(home, storeDirName)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.Chmod(dir, 0o755))

		_, err := ensureTimestampFilePath()
		require.NoError(t, err)

		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	})

	t.Run("rejects existing regular file at store path", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		conflict := filepath.Join(home, storeDirName)
		require.NoError(t, os.WriteFile(conflict, []byte("not a dir"), 0o600))

		_, err := ensureTimestampFilePath()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "file with the same name")
	})
}

func TestReadLastLoggedTime(t *testing.T) {
	t.Parallel()

	t.Run("missing file returns zero time", func(t *testing.T) {
		t.Parallel()

		got, err := readLastLoggedTime(filepath.Join(t.TempDir(), "missing"))
		require.NoError(t, err)
		assert.True(t, got.IsZero())
	})

	t.Run("trims trailing newline and whitespace", func(t *testing.T) {
		t.Parallel()

		p := filepath.Join(t.TempDir(), timestampFile)
		require.NoError(t, os.WriteFile(p, []byte("2026-04-01\n"), 0o600))

		got, err := readLastLoggedTime(p)
		require.NoError(t, err)
		assert.Equal(t, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), got)
	})
}

type fakePosthogClient struct {
	posthog.Client

	enqueueErr error
	enqueued   []posthog.Message
}

func (f *fakePosthogClient) Enqueue(msg posthog.Message) error {
	if f.enqueueErr != nil {
		return f.enqueueErr
	}

	f.enqueued = append(f.enqueued, msg)

	return nil
}

func (f *fakePosthogClient) Close() error { return nil }

// Not parallel: mutates package-level PostHog state and HOME.
func TestPosthogTimestampWrittenOnlyAfterSuccessfulRunningCapture(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Cleanup(PosthogClose)

	tsPath := filepath.Join(home, storeDirName, timestampFile)

	// PosthogInit must not write last_logged_time before any event is captured.
	PosthogInit("test-api-key")
	assert.NoFileExists(t, tsPath, "PosthogInit must not write timestamp file before capture")

	// Swap in a fake client so no network calls occur and we can simulate Enqueue errors.
	fake := &fakePosthogClient{enqueueErr: errors.New("enqueue failed")}

	posthogMu.Lock()
	prev := posthogClient
	posthogClient = fake
	posthogMu.Unlock()

	if prev != nil {
		_ = prev.Close()
	}

	// A failed RunningEvent enqueue must not persist last_logged_time.
	PosthogCaptureEvent(RunningEvent, nil)
	assert.NoFileExists(t, tsPath, "failed Enqueue must not write timestamp file")

	// Non-RunningEvent captures must not write last_logged_time.
	fake.enqueueErr = nil

	PosthogCaptureEvent("other-event", nil)
	assert.Len(t, fake.enqueued, 1)
	assert.NoFileExists(t, tsPath, "non-RunningEvent must not write timestamp file")

	// A successful RunningEvent capture writes today's date and suppresses same-day duplicates.
	PosthogCaptureEvent(RunningEvent, nil)
	assert.Len(t, fake.enqueued, 2)
	require.FileExists(t, tsPath)

	raw, err := os.ReadFile(tsPath)
	require.NoError(t, err)
	assert.Equal(t, time.Now().Format(time.DateOnly), string(raw))

	PosthogCaptureEvent(RunningEvent, nil)
	assert.Len(t, fake.enqueued, 2, "second RunningEvent on the same day must be skipped")
}
