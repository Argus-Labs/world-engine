package snapshot_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/snapshot"
)

// fake returns snapshot-shaped bytes for tick: any message under a valid trailer.
func fake(tick world.TickNum) []byte {
	return snapshot.Seal([]byte{0x20, byte(tick)})
}

// recorder collects what a writer reports.
type recorder struct {
	mu      sync.Mutex
	durable []world.TickNum
	failed  []error
}

func (r *recorder) options(dir string) snapshot.WriterOptions {
	return snapshot.WriterOptions{
		Dir: dir,
		Durable: func(through world.TickNum) {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.durable = append(r.durable, through)
		},
		Failed: func(err error) {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.failed = append(r.failed, err)
		},
	}
}

func (r *recorder) durables() []world.TickNum {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.durable)
}

func ticks(t *testing.T, dir string) []world.TickNum {
	t.Helper()

	got, err := snapshot.Ticks(dir)
	if err != nil {
		t.Fatal(err)
	}

	return got
}

func TestWriterWritesRetainsAndReportsDurable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	var rec recorder

	w, err := snapshot.NewWriter(rec.options(dir))
	if err != nil {
		t.Fatal(err)
	}

	for tick := world.TickNum(1); tick <= 5; tick++ {
		w.Submit(tick, fake(tick))

		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	if got, want := rec.durables(), []world.TickNum{1, 2, 3, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("durable = %v, want %v", got, want)
	}

	if got, want := ticks(t, dir), []world.TickNum{5, 4}; !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v (retain 2)", got, want)
	}

	f, err := snapshot.Latest(dir)
	if err != nil {
		t.Fatal(err)
	}

	if f.Tick != 5 || !slices.Equal(f.Data, fake(5)) {
		t.Fatalf("Latest = tick %d, want 5", f.Tick)
	}

	if tick, ok := w.DurableTick(); !ok || tick != 5 {
		t.Fatalf("DurableTick = %d, %v", tick, ok)
	}
}

// TestWriterLatestWins blocks the writer on its first write, submits many snapshots, and checks
// that only the last of them is written after it, that Submit never blocked, and that Durable only
// goes up.
func TestWriterLatestWins(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	release := make(chan struct{})
	entered := make(chan struct{}, 1)

	var once sync.Once

	var rec recorder

	opts := rec.options(dir)
	opts.Retain = 100

	w, err := snapshot.NewWriterWithHook(opts, func(point string) error {
		if point == "write" {
			once.Do(func() {
				entered <- struct{}{}

				<-release
			})
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	w.Submit(1, fake(1))
	<-entered

	const last = 200

	var wg sync.WaitGroup

	wg.Go(func() {
		for tick := world.TickNum(2); tick <= last; tick++ {
			buf := w.Buffer()
			w.Submit(tick, append(buf, fake(tick)...))
		}
	})
	wg.Go(func() {
		for range last {
			_, _ = w.DurableTick()
		}
	})
	wg.Wait()

	close(release)

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	if got, want := rec.durables(), []world.TickNum{1, last}; !slices.Equal(got, want) {
		t.Fatalf("durable = %v, want %v", got, want)
	}

	if got, want := ticks(t, dir), []world.TickNum{last, 1}; !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
}

func TestWriterDurableNeverGoesBack(t *testing.T) {
	t.Parallel()

	var rec recorder

	w, err := snapshot.NewWriter(rec.options(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}

	for _, tick := range []world.TickNum{5, 3, 5, 7, 6} {
		w.Submit(tick, fake(tick))

		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	if got, want := rec.durables(), []world.TickNum{5, 7}; !slices.Equal(got, want) {
		t.Fatalf("durable = %v, want %v", got, want)
	}
}

func TestWriterFailureStopsAndReports(t *testing.T) {
	t.Parallel()

	for _, point := range []string{"write", "sync", "rename", "syncdir"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			boom := errors.New("disk on fire")

			var rec recorder

			w, err := snapshot.NewWriterWithHook(rec.options(dir), func(at string) error {
				if at == point {
					return boom
				}

				return nil
			})
			if err != nil {
				t.Fatal(err)
			}

			w.Submit(1, fake(1))

			if err := w.Flush(); !errors.Is(err, snapshot.ErrWriterFailed) || !errors.Is(err, boom) {
				t.Fatalf("Flush = %v", err)
			}

			w.Submit(2, fake(2)) // dropped

			if err := w.Close(); !errors.Is(err, snapshot.ErrWriterFailed) {
				t.Fatalf("Close = %v", err)
			}

			rec.mu.Lock()
			failed := len(rec.failed)
			rec.mu.Unlock()

			if failed != 1 || len(rec.durables()) != 0 {
				t.Fatalf("failed %d times, durable %v", failed, rec.durables())
			}

			if point != "syncdir" {
				if got := ticks(t, dir); len(got) != 0 {
					t.Fatalf("files = %v after a failed write", got)
				}
			}

			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if filepath.Ext(e.Name()) == ".tmp" {
					t.Fatalf("temporary file %s left behind", e.Name())
				}
			}
		})
	}
}

func TestWriterCloseFlushesPending(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	release := make(chan struct{})
	entered := make(chan struct{})

	var once sync.Once

	var rec recorder

	w, err := snapshot.NewWriterWithHook(rec.options(dir), func(point string) error {
		if point == "write" {
			once.Do(func() {
				close(entered)
				<-release
			})
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	w.Submit(1, fake(1))
	<-entered
	w.Submit(2, fake(2))

	done := make(chan error)

	go func() { done <- w.Close() }()

	close(release)

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if got, want := rec.durables(), []world.TickNum{1, 2}; !slices.Equal(got, want) {
		t.Fatalf("durable = %v, want %v", got, want)
	}
}

// TestCrashBetweenTempAndRename leaves a half-written temporary file for a newer tick, as a crash
// before the rename would: Latest still finds the previous snapshot, and the next writer removes
// the leftover.
func TestCrashBetweenTempAndRename(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	w, err := snapshot.NewWriter(snapshot.WriterOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}

	w.Submit(1, fake(1))

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	temp := filepath.Join(dir, snapshot.FileName(2)+".tmp")
	if err := os.WriteFile(temp, fake(2)[:3], 0o600); err != nil {
		t.Fatal(err)
	}

	f, err := snapshot.Latest(dir)
	if err != nil || f.Tick != 1 {
		t.Fatalf("Latest = %d, %v; want tick 1", f.Tick, err)
	}

	w, err = snapshot.NewWriter(snapshot.WriterOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(temp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("leftover temporary file: %v", err)
	}
}

func TestLatestFallsBackPastCorruptFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if _, err := snapshot.Latest(dir); !errors.Is(err, snapshot.ErrNoSnapshot) {
		t.Fatalf("empty dir: %v", err)
	}

	w, err := snapshot.NewWriter(snapshot.WriterOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}

	w.Submit(1, fake(1))
	_ = w.Flush()
	w.Submit(2, fake(2))

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	newest := filepath.Join(dir, snapshot.FileName(2))

	data, err := os.ReadFile(newest)
	if err != nil {
		t.Fatal(err)
	}

	data[0] ^= 0xff
	if err := os.WriteFile(newest, data, 0o600); err != nil {
		t.Fatal(err)
	}

	f, err := snapshot.Latest(dir)
	if err != nil || f.Tick != 1 || len(f.Skipped) != 1 || !errors.Is(f.Skipped[0], snapshot.ErrCorrupt) {
		t.Fatalf("Latest = tick %d, skipped %v, %v", f.Tick, f.Skipped, err)
	}

	if err := os.WriteFile(filepath.Join(dir, snapshot.FileName(1)), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := snapshot.Latest(dir); !errors.Is(err, snapshot.ErrCorrupt) {
		t.Fatalf("all corrupt: %v", err)
	}
}
