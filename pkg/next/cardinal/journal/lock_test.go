package journal_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// The lock tests run this test binary again as a child that opens a file storage on a directory
// and does what its standard input tells it to.
const (
	lockEnvDir = "M4_LOCK_DIR"
	lockWord   = "LOCK"
	lockPiece  = "child."
)

// TestLockChild is the child process of the lock tests. It opens the directory, says whether it
// got it, and then takes orders, one a line, until its input ends.
func TestLockChild(t *testing.T) {
	dir := os.Getenv(lockEnvDir)
	if dir == "" {
		t.Skip("this is the child process of the file storage's lock tests")
	}

	say := func(what string) {
		_, err := fmt.Fprintln(os.Stdout, lockWord, what)
		require.NoError(t, err)
	}

	storage, err := journal.NewFileStorage(dir)
	if errors.Is(err, journal.ErrLocked) {
		say("refused")

		return
	}

	require.NoError(t, err)
	say("held")

	ctx := testContext(t)
	orders := bufio.NewScanner(os.Stdin)

	for orders.Scan() {
		switch order := orders.Text(); order {
		case "write":
			require.NoError(t, storage.AppendSegment(ctx, 1, []byte(lockPiece)))
			require.NoError(t, storage.SyncSegment(ctx, 1))
			say("wrote")
		case "close":
			require.NoError(t, storage.Close())
			say("closed")
		default:
			require.Fail(t, "an unknown order", order)
		}
	}

	// The input has ended. The storage is left open: the process ends, and the lock with it.
}

// lockedBuffer is a buffer the child's standard error is copied into by one goroutine while the
// test reads it from another.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// lockChild is a running TestLockChild.
type lockChild struct {
	t      *testing.T
	cmd    *exec.Cmd
	orders io.WriteCloser
	says   *bufio.Scanner
	stderr lockedBuffer
	other  []string
	done   bool
}

func startLockChild(t *testing.T, dir string) *lockChild {
	t.Helper()

	child := &lockChild{t: t, cmd: exec.Command(os.Args[0], "-test.run=^TestLockChild$", "-test.count=1")}

	child.cmd.Env = append(os.Environ(), lockEnvDir+"="+dir)
	child.cmd.Stderr = &child.stderr

	orders, err := child.cmd.StdinPipe()
	require.NoError(t, err)

	says, err := child.cmd.StdoutPipe()
	require.NoError(t, err)

	child.orders, child.says = orders, bufio.NewScanner(says)

	require.NoError(t, child.cmd.Start())

	// A child that hangs is killed, which ends whatever the test is waiting for from it.
	watchdog := time.AfterFunc(2*time.Minute, func() { _ = child.cmd.Process.Kill() })

	t.Cleanup(func() {
		watchdog.Stop()

		if !child.done {
			_ = child.cmd.Process.Kill()
			_ = child.cmd.Wait()
		}
	})

	return child
}

func (c *lockChild) output() string {
	return strings.Join(c.other, "\n") + "\n" + c.stderr.String()
}

// expect waits for the child to say something, and requires it to be what.
func (c *lockChild) expect(what string) {
	c.t.Helper()

	for c.says.Scan() {
		word, said, ok := strings.Cut(c.says.Text(), " ")
		if !ok || word != lockWord {
			c.other = append(c.other, c.says.Text())

			continue
		}

		require.Equal(c.t, what, said, "the child's output:\n%s", c.output())

		return
	}

	require.Fail(c.t, "the child ended", "waiting for %q; its output:\n%s", what, c.output())
}

func (c *lockChild) order(what string) {
	c.t.Helper()

	_, err := io.WriteString(c.orders, what+"\n")
	require.NoError(c.t, err)
}

// end lets the child run to its end, which it reaches without closing its storage.
func (c *lockChild) end() {
	c.t.Helper()

	require.NoError(c.t, c.orders.Close())

	for c.says.Scan() {
		c.other = append(c.other, c.says.Text())
	}

	err := c.cmd.Wait()
	c.done = true

	require.NoError(c.t, err, "the child's output:\n%s", c.output())
}

// kill kills the child where it stands, and returns once it is dead.
func (c *lockChild) kill() {
	c.t.Helper()

	require.NoError(c.t, c.cmd.Process.Kill())

	err := c.cmd.Wait()
	c.done = true

	exit, failed := errors.AsType[*exec.ExitError](err)
	require.True(c.t, failed, "the child ended by itself: %v", err)

	status, ok := exit.Sys().(syscall.WaitStatus)
	require.True(c.t, ok)
	require.True(c.t, status.Signaled() && status.Signal() == syscall.SIGKILL, "the child's end: %v", err)
}

// listing returns the names and sizes of what a directory holds.
func listing(t *testing.T, dir string) map[string]int64 {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	sizes := make(map[string]int64, len(entries))

	for _, entry := range entries {
		info, err := entry.Info()
		require.NoError(t, err)

		sizes[entry.Name()] = info.Size()
	}

	return sizes
}

// TestFileStorageLockBetweenProcesses: a directory one process has open is refused to every
// other, by name and without anything in it being touched, until the storage is closed. The lock
// goes with the Close, not with the process, and it works whichever process came first.
func TestFileStorageLockBetweenProcesses(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	dir := filepath.Join(t.TempDir(), "shard")

	holder := startLockChild(t, dir)
	holder.expect("held")
	holder.order("write")
	holder.expect("wrote")

	// What a storage in the middle of writing a snapshot has in its directory. An open that
	// cleared it away would take the snapshot from under the storage that holds the lock.
	temp := filepath.Join(dir, "00000000000000000007.snap.tmp")
	require.NoError(t, os.WriteFile(temp, []byte("half a snapshot"), 0o600))

	before := listing(t, dir)
	require.Equal(t, map[string]int64{
		"LOCK": 0, "00000000000000000001.seg": int64(len(lockPiece)), filepath.Base(temp): 15,
	}, before)

	// This process is refused.
	_, err := journal.NewFileStorage(dir)
	require.ErrorIs(t, err, journal.ErrLocked)
	require.ErrorContains(t, err, dir)
	require.Equal(t, before, listing(t, dir))

	// So is a third.
	third := startLockChild(t, dir)
	third.expect("refused")
	third.end()
	require.Equal(t, before, listing(t, dir))

	// The holder still has what it had, and can write.
	holder.order("write")
	holder.expect("wrote")

	// It closes its storage and lives on, and the directory is free.
	holder.order("close")
	holder.expect("closed")

	storage, err := journal.NewFileStorage(dir)
	require.NoError(t, err)

	data, err := storage.ReadSegment(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, lockPiece+lockPiece, string(data))

	// The open that got the directory is the one that tidies it.
	_, err = os.Stat(temp)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Now this process holds it, and another is refused.
	late := startLockChild(t, dir)
	late.expect("refused")
	late.end()

	require.NoError(t, storage.AppendSegment(ctx, 1, []byte("parent.")))
	require.NoError(t, storage.Close())

	// And once it is closed here, another gets it.
	last := startLockChild(t, dir)
	last.expect("held")
	last.order("write")
	last.expect("wrote")
	last.end()
	holder.end()

	data, err = os.ReadFile(filepath.Join(dir, "00000000000000000001.seg"))
	require.NoError(t, err)
	require.Equal(t, lockPiece+lockPiece+"parent."+lockPiece, string(data))
}

// TestFileStorageLockDiesWithItsProcess: a process that is killed with a directory open does not
// keep it. The next open succeeds at once, with nothing to clean up: this is every start after a
// crash.
func TestFileStorageLockDiesWithItsProcess(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	dir := t.TempDir()

	const rounds = 8

	for round := 1; round <= rounds; round++ {
		holder := startLockChild(t, dir)
		holder.expect("held")
		holder.order("write")
		holder.expect("wrote")

		_, err := journal.NewFileStorage(dir)
		require.ErrorIs(t, err, journal.ErrLocked, "round %d", round)

		holder.kill()

		storage, err := journal.NewFileStorage(dir)
		require.NoError(t, err, "round %d: the first open after the kill", round)

		data, err := storage.ReadSegment(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, strings.Repeat(lockPiece, round), string(data))
		require.NoError(t, storage.Close())
	}
}

// TestFileStorageLock: the lock inside one process. Two storages on one directory are two
// storages, wherever they are; a closed one has given the directory up for good.
func TestFileStorageLock(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	dir := t.TempDir()

	first, err := journal.NewFileStorage(dir)
	require.NoError(t, err)
	require.NoError(t, first.AppendSegment(ctx, 1, []byte("one")))
	require.NoError(t, first.WriteSnapshot(ctx, 5, []byte("state")))

	// A snapshot the first storage might be in the middle of writing.
	temp := filepath.Join(dir, "00000000000000000009.snap.tmp")
	require.NoError(t, os.WriteFile(temp, []byte("half"), 0o600))

	before := listing(t, dir)
	require.Len(t, before, 4)

	// The same directory by another name is the same directory: the lock is on the file, not on
	// the path it was opened by.
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))

	for _, path := range []string{dir, dir + string(filepath.Separator), link} {
		_, err = journal.NewFileStorage(path)
		require.ErrorIs(t, err, journal.ErrLocked, path)
		require.ErrorContains(t, err, path)
	}

	require.Equal(t, before, listing(t, dir))
	require.NoError(t, first.AppendSegment(ctx, 1, []byte("two")), "the holder is not disturbed")

	// Closing frees it, once: a second Close is not a second unlock.
	require.NoError(t, first.Close())

	second, err := journal.NewFileStorage(dir)
	require.NoError(t, err)
	require.NoError(t, first.Close())

	_, err = journal.NewFileStorage(dir)
	require.ErrorIs(t, err, journal.ErrLocked, "the second storage holds the directory")

	// A closed storage does not touch the directory again, to read or to write.
	closed := map[string]func() error{
		"Segments":       func() error { _, err := first.Segments(ctx); return err },
		"ReadSegment":    func() error { _, err := first.ReadSegment(ctx, 1); return err },
		"AppendSegment":  func() error { return first.AppendSegment(ctx, 1, []byte("late")) },
		"SyncSegment":    func() error { return first.SyncSegment(ctx, 1) },
		"RemoveSegment":  func() error { return first.RemoveSegment(ctx, 1) },
		"Snapshots":      func() error { _, err := first.Snapshots(ctx); return err },
		"ReadSnapshot":   func() error { _, err := first.ReadSnapshot(ctx, 5); return err },
		"WriteSnapshot":  func() error { return first.WriteSnapshot(ctx, 9, []byte("late")) },
		"RemoveSnapshot": func() error { return first.RemoveSnapshot(ctx, 5) },
	}

	for name, call := range closed {
		require.ErrorIs(t, call(), os.ErrClosed, name)
	}

	data, err := second.ReadSegment(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, "onetwo", string(data))

	snapshots, err := second.Snapshots(ctx)
	require.NoError(t, err)
	require.Equal(t, []uint64{5}, snapshots)
	require.NoError(t, second.Close())
}

// TestFileStorageLockRace: of many opens of one directory at the same moment, one gets it.
func TestFileStorageLockRace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	const (
		rounds  = 25
		openers = 16
	)

	for round := range rounds {
		var (
			wg      sync.WaitGroup
			start   = make(chan struct{})
			refused atomic.Int64
			mu      sync.Mutex
			won     []*journal.FileStorage
		)

		for range openers {
			wg.Go(func() {
				<-start

				storage, err := journal.NewFileStorage(dir)

				switch {
				case err == nil:
					mu.Lock()

					won = append(won, storage)

					mu.Unlock()
				case errors.Is(err, journal.ErrLocked):
					refused.Add(1)
				}
			})
		}

		close(start)
		wg.Wait()

		require.Len(t, won, 1, "round %d", round)
		require.Equal(t, int64(openers-1), refused.Load(), "round %d", round)
		require.NoError(t, won[0].Close())
	}
}

// bumpTick is a tick with one command in it.
func bumpTick(seq uint64) cardinal.TickInput {
	return cardinal.TickInput{Inputs: []cardinal.Input{{Sender: player("lock"), Seq: seq, Body: Bump{By: 2}}}}
}

// TestJournalCloseFreesTheDirectory: the lock is the storage's, and a journal closes its storage,
// however the journal ends: stopped cleanly through its driver, closed, closed before it ever
// recovered a shard, or closed after it failed.
func TestJournalCloseFreesTheDirectory(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	dir := t.TempDir()

	open := func() *journal.FileStorage {
		storage, err := journal.NewFileStorage(dir)
		require.NoError(t, err)

		return storage
	}

	locked := func(when string) {
		_, err := journal.NewFileStorage(dir)
		require.ErrorIs(t, err, journal.ErrLocked, when)
	}

	// A clean stop.
	first := newLab(t)
	_, driver, _ := first.start(t, open(), first.options())

	_, err := driver.Tick(bumpTick(1))
	require.NoError(t, err)
	locked("while the shard runs")
	require.NoError(t, driver.Close(ctx))

	// A journal closed without a stop.
	second := newLab(t)
	j, driver, recovery := second.start(t, open(), second.options())

	require.Equal(t, first.shard.Digest(), second.shard.Digest())
	require.Equal(t, first.shard.TickNum(), recovery.Tick)

	_, err = driver.Tick(bumpTick(2))
	require.NoError(t, err)
	locked("after a recovery")
	require.NoError(t, j.Close(ctx))

	// A journal that never recovered a shard: one whose options the host got wrong and gave up on.
	third := newLab(t)

	j, err = journal.Open(open(), third.options())
	require.NoError(t, err)
	locked("before a recovery")
	require.NoError(t, j.Close(ctx))

	// A journal that failed: its storage was closed under it, and the write after that is refused.
	fourth := newLab(t)
	storage := open()
	j, driver, _ = fourth.start(t, storage, fourth.options())

	require.Equal(t, second.shard.Digest(), fourth.shard.Digest())
	require.NoError(t, storage.Close())

	// The tick does not wait for storage. It reports the journal's failure only when the writer
	// met it while the tick ran, and the tick's commit record could no longer be logged.
	if _, err = driver.Tick(bumpTick(3)); err != nil {
		require.ErrorIs(t, err, journal.ErrFailed)
		require.ErrorIs(t, err, os.ErrClosed)
	}

	require.Eventually(t, func() bool { return j.Err() != nil }, time.Minute, time.Millisecond)
	require.ErrorIs(t, j.Err(), journal.ErrFailed)
	require.ErrorIs(t, j.Err(), os.ErrClosed)
	require.ErrorIs(t, j.Close(ctx), journal.ErrFailed)

	// Nothing of the tick that could not be written is there, and the directory is free.
	fifth := newLab(t)
	j, _, recovery = fifth.start(t, open(), fifth.options())

	require.Equal(t, second.shard.TickNum(), recovery.Tick)
	require.Equal(t, second.shard.Digest(), fifth.shard.Digest())
	require.NoError(t, j.Close(ctx))
	require.NoError(t, open().Close())
}
