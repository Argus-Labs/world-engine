package snapshot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/argus-labs/world-engine/world"
)

const (
	filePrefix = "snapshot-"
	fileSuffix = ".wsnap"
	tempSuffix = ".tmp"

	filePerm = 0o600
	dirPerm  = 0o750

	// DefaultRetain is how many snapshot files a Writer keeps when WriterOptions.Retain is zero.
	DefaultRetain = 2
)

// FileName returns the name of the snapshot file of tick: "snapshot-<tick>.wsnap", the tick
// zero-padded to twenty digits so that names sort by tick.
func FileName(tick world.TickNum) string {
	return fmt.Sprintf("%s%020d%s", filePrefix, uint64(tick), fileSuffix)
}

// parseFileName returns the tick of a snapshot file name, and false for any other name.
func parseFileName(name string) (world.TickNum, bool) {
	digits, ok := strings.CutPrefix(name, filePrefix)
	if !ok {
		return 0, false
	}

	digits, ok = strings.CutSuffix(digits, fileSuffix)
	if !ok {
		return 0, false
	}

	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || FileName(world.TickNum(n)) != name {
		return 0, false
	}

	return world.TickNum(n), true
}

// Ticks returns the ticks of the snapshot files in dir, newest first. A missing directory holds
// none.
func Ticks(dir string) ([]world.TickNum, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}

	var ticks []world.TickNum

	for _, entry := range entries {
		if tick, ok := parseFileName(entry.Name()); ok && entry.Type().IsRegular() {
			ticks = append(ticks, tick)
		}
	}

	slices.Sort(ticks)
	slices.Reverse(ticks)

	return ticks, nil
}

// File is a snapshot file Latest found.
type File struct {
	Tick world.TickNum
	Path string
	// Data is the file's contents, checksum verified: pass it to Decode.
	Data []byte
	// Skipped lists why each newer file was passed over: each error wraps ErrCorrupt.
	Skipped []error
}

// Latest returns the newest snapshot file in dir whose checksum holds, falling back to older
// retained files when a newer one is corrupt. It returns an error wrapping ErrNoSnapshot when
// dir holds no snapshot file, and one wrapping ErrCorrupt when every file is corrupt.
func Latest(dir string) (File, error) {
	ticks, err := Ticks(dir)
	if err != nil {
		return File{}, err
	}

	if len(ticks) == 0 {
		return File{}, fmt.Errorf("%w in %s", ErrNoSnapshot, dir)
	}

	var skipped []error

	for _, tick := range ticks {
		path := filepath.Join(dir, FileName(tick))

		data, err := os.ReadFile(path)
		if err != nil {
			return File{}, fmt.Errorf("snapshot: %w", err)
		}

		if err := Verify(data); err != nil {
			skipped = append(skipped, fmt.Errorf("%s: %w", path, err))
			continue
		}

		return File{Tick: tick, Path: path, Data: data, Skipped: skipped}, nil
	}

	return File{Skipped: skipped}, fmt.Errorf("every snapshot in %s is corrupt: %w", dir, errors.Join(skipped...))
}

// WriterOptions configures a Writer.
type WriterOptions struct {
	// Dir is the directory snapshot files are written to. It is created if missing.
	Dir string
	// Retain is how many of the newest snapshot files to keep. Zero means DefaultRetain.
	Retain int
	// Durable is called, from the writer's goroutine, each time a snapshot of a tick later than
	// any before is on disk, with that tick. Ticks only go up. It must not block for long: the
	// next write waits for it.
	Durable func(through world.TickNum)
	// Failed is called once, from the writer's goroutine, when a write fails, with an error that
	// wraps ErrWriterFailed. The writer writes nothing after it: the host must halt the shard.
	Failed func(err error)
}

// pending is a snapshot submitted and not yet written.
type pending struct {
	tick world.TickNum
	data []byte
}

// Writer writes snapshots to disk off the tick loop. It holds a single pending slot: Submit
// replaces any snapshot submitted and not yet started, so a slow disk costs durability latency,
// never tick time, and never more than one snapshot of memory beyond the one being written.
//
// A write goes to a temporary file, which is synced, renamed over the snapshot's name, and the
// directory synced: a reader finds the old file or the new one, never part of one. Then the
// oldest files beyond Retain are removed, a halt record older than the snapshot is cleared (see
// RecordHalt), and Durable is called.
//
// A Writer is safe for concurrent use.
type Writer struct {
	opts WriterOptions

	mu   sync.Mutex
	cond *sync.Cond
	// slot is the pending snapshot, if any.
	slot    *pending
	writing bool
	closed  bool
	err     error
	// durable is the latest tick Durable was called with.
	durable world.TickNum
	durOK   bool
	// spare holds buffers the writer is done with, for Buffer.
	spare [][]byte
	// haltTick is the snapshot tick of the halt record found at start, if any.
	haltTick world.TickNum
	halted   bool

	done chan struct{}
	// hook, when set, is called at named points of a write; a non-nil error fails the write
	// there. Tests use it.
	hook func(point string) error
}

// NewWriter creates the directory, removes temporary files a crash left behind, and starts the
// writer's goroutine. Close it to flush and stop.
func NewWriter(opts WriterOptions) (*Writer, error) {
	return newWriter(opts, nil)
}

func newWriter(opts WriterOptions, hook func(string) error) (*Writer, error) {
	if opts.Dir == "" {
		return nil, errors.New("snapshot: the writer has no directory")
	}

	if opts.Retain <= 0 {
		opts.Retain = DefaultRetain
	}

	if err := os.MkdirAll(opts.Dir, dirPerm); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}

	if err := removeTemporary(opts.Dir); err != nil {
		return nil, err
	}

	w := &Writer{opts: opts, done: make(chan struct{}), hook: hook}
	w.cond = sync.NewCond(&w.mu)

	rec, ok, err := ReadHalt(opts.Dir)
	if err != nil {
		return nil, err
	}

	if ok {
		w.haltTick, w.halted = rec.SnapshotTick, true
	}

	go w.run()

	return w, nil
}

// removeTemporary removes the temporary files an interrupted write left in dir.
func removeTemporary(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}

	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), tempSuffix) {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return fmt.Errorf("snapshot: remove leftover temporary file: %w", err)
			}
		}
	}

	return nil
}

// Buffer returns an empty buffer the writer is done with, to encode the next snapshot into with
// AppendEncode, or nil when it has none. Reusing buffers keeps encoding free of allocation.
func (w *Writer) Buffer() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()

	if n := len(w.spare); n > 0 {
		b := w.spare[n-1]
		w.spare = w.spare[:n-1]

		return b[:0]
	}

	return nil
}

// recycle keeps b for Buffer. The caller holds mu.
func (w *Writer) recycle(b []byte) {
	const keep = 2

	if len(w.spare) < keep && b != nil {
		w.spare = append(w.spare, b)
	}
}

// Submit hands the writer the snapshot of tick, replacing any snapshot submitted and not yet
// started. It never blocks on the disk. The writer owns data from now on. After a failure or
// Close, Submit drops data.
func (w *Writer) Submit(tick world.TickNum, data []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.err != nil {
		w.recycle(data)
		return
	}

	if w.slot != nil {
		w.recycle(w.slot.data)
	}

	w.slot = &pending{tick: tick, data: data}
	w.cond.Broadcast()
}

// DurableTick returns the latest tick whose snapshot is on disk, and false when none has been
// written yet.
func (w *Writer) DurableTick() (world.TickNum, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.durable, w.durOK
}

// Err returns the error that stopped the writer, or nil.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.err
}

// Flush waits until every snapshot submitted so far is written, or the writer has failed, and
// returns the writer's error.
func (w *Writer) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	for (w.slot != nil || w.writing) && w.err == nil {
		w.cond.Wait()
	}

	return w.err
}

// Close writes the pending snapshot, if any, waits for the writer to stop, and returns its
// error. Closing again returns the same error.
func (w *Writer) Close() error {
	w.mu.Lock()
	w.closed = true
	w.cond.Broadcast()
	w.mu.Unlock()

	<-w.done

	return w.Err()
}

func (w *Writer) run() {
	defer close(w.done)

	for {
		w.mu.Lock()

		for w.slot == nil && !w.closed && w.err == nil {
			w.cond.Wait()
		}

		if w.slot == nil || w.err != nil {
			w.mu.Unlock()
			return
		}

		job := w.slot
		w.slot = nil
		w.writing = true
		w.mu.Unlock()

		if err := w.write(job); err != nil {
			w.fail(job, err)
			return
		}

		w.mu.Lock()
		advance := !w.durOK || job.tick > w.durable

		if advance {
			w.durable, w.durOK = job.tick, true
		}

		w.mu.Unlock()

		// Durable runs before the write counts as finished, so that Flush and Close return only
		// once the host has heard of every write.
		if advance && w.opts.Durable != nil {
			w.opts.Durable(job.tick)
		}

		w.mu.Lock()
		w.writing = false
		w.recycle(job.data)
		w.cond.Broadcast()
		w.mu.Unlock()
	}
}

// fail stops the writer after a failed write: Failed is told first, then Flush and Close return
// the error.
func (w *Writer) fail(job *pending, cause error) {
	err := fmt.Errorf("%w: tick %d: %w", ErrWriterFailed, job.tick, cause)

	if w.opts.Failed != nil {
		w.opts.Failed(err)
	}

	w.mu.Lock()
	w.err = err
	w.writing = false

	if w.slot != nil {
		w.recycle(w.slot.data)
		w.slot = nil
	}

	w.recycle(job.data)
	w.cond.Broadcast()
	w.mu.Unlock()
}

func (w *Writer) at(point string) error {
	if w.hook == nil {
		return nil
	}

	return w.hook(point)
}

// write puts one snapshot on disk, removes the files beyond Retain and clears a stale halt
// record.
func (w *Writer) write(job *pending) error {
	dir := w.opts.Dir
	final := filepath.Join(dir, FileName(job.tick))

	if err := writeFileAtomic(dir, final, job.data, w.at); err != nil {
		return err
	}

	if err := w.prune(); err != nil {
		return err
	}

	if w.halted && job.tick > w.haltTick {
		if err := ClearHalt(dir); err != nil {
			return err
		}

		w.halted = false
	}

	return nil
}

// prune removes the oldest snapshot files beyond Retain.
func (w *Writer) prune() error {
	ticks, err := Ticks(w.opts.Dir)
	if err != nil {
		return err
	}

	if len(ticks) <= w.opts.Retain {
		return nil
	}

	for _, tick := range ticks[w.opts.Retain:] {
		err := os.Remove(filepath.Join(w.opts.Dir, FileName(tick)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove old snapshot: %w", err)
		}
	}

	return nil
}

// writeFileAtomic writes data to a temporary file in dir, syncs it, renames it to final and
// syncs dir. at is called at each step and fails the write when it returns an error.
func writeFileAtomic(dir, final string, data []byte, at func(string) error) error {
	temp := final + tempSuffix

	f, err := os.OpenFile(temp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, filePerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", temp, err)
	}

	err = at("write")
	if err == nil {
		_, err = f.Write(data)
	}

	if err == nil {
		err = at("sync")
	}

	if err == nil {
		err = f.Sync()
	}

	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err == nil {
		err = at("rename")
	}

	if err == nil {
		err = os.Rename(temp, final)
	}

	if err != nil {
		return errors.Join(fmt.Errorf("write %s: %w", final, err), removeIfExists(temp))
	}

	if err := at("syncdir"); err != nil {
		return err
	}

	return syncDir(dir)
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}

	return nil
}

// syncDir makes the directory's entries survive a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}

	err = d.Sync()

	if cerr := d.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}

	return nil
}
