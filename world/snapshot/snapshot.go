// Package snapshot implements Slim v4's opt-in whole-state persistence.
//
// Shards whose root Game does not implement [world.Snapshotter] pay zero snapshot overhead.
// When enabled, the engine wraps its own section (tick, nextID, initPending, and all registered
// sync stores) around the game's Snapshot(w) payload, stamps the file with buildStamp, and seals it
// with a CRC-32C trailer. On restart, a buildStamp mismatch discards the snapshot cleanly; on a
// mid-tick panic, [Quarantine] renames the active snapshot aside so a poison snapshot never loops.
package snapshot

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/argus-labs/world-engine/world"
)

const (
	// Format is the current Slim v4 binary snapshot layout version.
	Format uint32 = 1

	// LatestFilename is the atomic snapshot file kept in the shard's snapshot directory.
	LatestFilename = "latest.snap"

	magicBytes = "WSv4"
	headerMin  = 4 + 4 + 4 + 4 + 4 // magic + format + stampLen + engineLen + userLen
	crcSize    = 4
)

var (
	// ErrCorrupt reports truncated, bad-magic, or CRC-mismatched snapshot bytes.
	ErrCorrupt = errors.New("snapshot: corrupt file")
	// ErrUnsupportedFormat reports a snapshot written by a different format version.
	ErrUnsupportedFormat = errors.New("snapshot: unsupported format")
)

func castagnoliTable() *crc32.Table {
	return crc32.MakeTable(crc32.Castagnoli)
}

// Encode serializes w's engine state and optional [world.Snapshotter] payload, stamped with
// buildStamp and sealed with a CRC-32C trailer.
func Encode(w *world.World, buildStamp string) ([]byte, error) {
	var engBuf, userBuf bytes.Buffer
	if err := w.EncodeEngineState(&engBuf); err != nil {
		return nil, fmt.Errorf("snapshot: encode engine state: %w", err)
	}

	if snap, ok := w.Game().(world.Snapshotter); ok {
		if err := snap.Snapshot(&userBuf); err != nil {
			return nil, fmt.Errorf("snapshot: encode game state: %w", err)
		}
	}

	eng := engBuf.Bytes()
	usr := userBuf.Bytes()

	total := headerMin + len(buildStamp) + len(eng) + len(usr) + crcSize
	out := make([]byte, 0, total)

	out = append(out, magicBytes...)
	out = binary.LittleEndian.AppendUint32(out, Format)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(buildStamp))) //nolint:gosec // G115: short build stamp
	out = binary.LittleEndian.AppendUint32(out, uint32(len(eng)))        //nolint:gosec // G115: bounded snapshot size
	out = binary.LittleEndian.AppendUint32(out, uint32(len(usr)))        //nolint:gosec // G115: bounded snapshot size
	out = append(out, buildStamp...)
	out = append(out, eng...)
	out = append(out, usr...)

	sum := crc32.Checksum(out, castagnoliTable())
	out = binary.LittleEndian.AppendUint32(out, sum)

	return out, nil
}

// Restore verifies raw's checksum and buildStamp, restoring w if buildStamp matches.
// If buildStamp does not match the running binary, Restore returns (false, nil) so the caller
// logs and boots fresh rather than mis-decoding changed private structs.
func Restore(w *world.World, raw []byte, buildStamp string) (bool, error) {
	if len(raw) < headerMin+crcSize {
		return false, fmt.Errorf("%w: too short (%d bytes)", ErrCorrupt, len(raw))
	}

	bodyEnd := len(raw) - crcSize
	wantCRC := binary.LittleEndian.Uint32(raw[bodyEnd:])
	gotCRC := crc32.Checksum(raw[:bodyEnd], castagnoliTable())

	if gotCRC != wantCRC {
		return false, fmt.Errorf("%w: crc mismatch", ErrCorrupt)
	}

	if string(raw[:4]) != magicBytes {
		return false, fmt.Errorf("%w: bad magic", ErrCorrupt)
	}

	format := binary.LittleEndian.Uint32(raw[4:8])
	if format != Format {
		return false, fmt.Errorf("%w: got %d, want %d", ErrUnsupportedFormat, format, Format)
	}

	stampLen := int(binary.LittleEndian.Uint32(raw[8:12]))
	engLen := int(binary.LittleEndian.Uint32(raw[12:16]))
	usrLen := int(binary.LittleEndian.Uint32(raw[16:20]))

	if headerMin+stampLen+engLen+usrLen != bodyEnd {
		return false, fmt.Errorf("%w: section length mismatch", ErrCorrupt)
	}

	pos := headerMin
	fileStamp := string(raw[pos : pos+stampLen])
	pos += stampLen

	if fileStamp != buildStamp {
		return false, nil
	}

	engBytes := raw[pos : pos+engLen]
	pos += engLen
	usrBytes := raw[pos : pos+usrLen]

	var userRestore func() error
	if snap, ok := w.Game().(world.Snapshotter); ok {
		userRestore = func() error {
			return snap.Restore(bytes.NewReader(usrBytes))
		}
	}

	if err := w.DecodeEngineState(engBytes, userRestore); err != nil {
		return false, err
	}

	return true, nil
}

// LoadLatest restores dir/latest.snap into w if present and matching buildStamp.
// Returns (false, nil) if no snapshot file exists or if buildStamp differs.
func LoadLatest(dir string, w *world.World, buildStamp string) (bool, error) {
	if dir == "" {
		return false, nil
	}

	path := filepath.Join(dir, LatestFilename)

	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, fmt.Errorf("snapshot: read %s: %w", path, err)
	}

	return Restore(w, raw, buildStamp)
}

// Quarantine renames dir/latest.snap aside after a mid-tick panic so a poison snapshot cannot
// cause an infinite CrashLoopBackOff on restart.
func Quarantine(dir string) error {
	if dir == "" {
		return nil
	}

	src := filepath.Join(dir, LatestFilename)
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	dst := filepath.Join(dir, fmt.Sprintf("%s.quarantined.%d", LatestFilename, time.Now().UnixNano()))

	return os.Rename(src, dst)
}

// WriteAtomic writes data to dir/latest.snap via temp file + fsync + atomic rename + dir fsync.
func WriteAtomic(dir string, data []byte) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("snapshot: mkdir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".latest-*.tmp")
	if err != nil {
		return fmt.Errorf("snapshot: create temp: %w", err)
	}

	tmpPath := tmp.Name()
	cleanup := true

	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("snapshot: write temp: %w", err)
	}

	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("snapshot: sync temp: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("snapshot: close temp: %w", err)
	}

	dst := filepath.Join(dir, LatestFilename)
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("snapshot: rename: %w", err)
	}

	cleanup = false

	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}

	return nil
}

// Writer is a single-slot latest-wins asynchronous snapshot writer.
type Writer struct {
	dir       string
	onDurable func(world.TickNum)

	mu      sync.Mutex
	pending []byte
	tick    world.TickNum
	hasWork bool
	closed  bool
	aborted bool
	err     error

	durableTick atomic.Uint64
	durableCh   chan struct{}

	notify chan struct{}
	done   chan struct{}
}

// NewWriter starts an async snapshot writer targeting dir. onDurable (optional) is invoked
// monotonically whenever a snapshot finishes fsyncing to disk. For single-threaded delivery on
// the tick-loop goroutine, pass nil for onDurable and poll [Writer.DurableCh] / [Writer.DurableTick].
func NewWriter(dir string, onDurable func(world.TickNum)) *Writer {
	w := &Writer{
		dir:       dir,
		onDurable: onDurable,
		durableCh: make(chan struct{}, 1),
		notify:    make(chan struct{}, 1),
		done:      make(chan struct{}),
	}

	go w.loop()

	return w
}

// DurableCh returns a channel signaled whenever [Writer.DurableTick] advances.
func (w *Writer) DurableCh() <-chan struct{} { return w.durableCh }

// DurableTick returns the highest tick durably fsynced to disk so far.
func (w *Writer) DurableTick() world.TickNum {
	return world.TickNum(w.durableTick.Load())
}

// Submit queues data for tick, overwriting any older unstarted snapshot (latest wins).
// Returns any prior fatal write error.
func (w *Writer) Submit(tick world.TickNum, data []byte) error {
	w.mu.Lock()
	if w.err != nil {
		err := w.err
		w.mu.Unlock()

		return err
	}

	if w.closed || w.aborted {
		w.mu.Unlock()
		return nil
	}

	w.pending = data
	w.tick = tick
	w.hasWork = true

	// Serialize notification with Close and Abort closing notify.
	select {
	case w.notify <- struct{}{}:
	default:
	}
	w.mu.Unlock()

	return nil
}

// Err returns the first fatal disk error encountered by the background writer, if any.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.err
}

// Abort discards any queued snapshot, stops the background writer, and waits for any in-flight
// disk write to finish so a subsequent [Quarantine] call cannot race with it.
func (w *Writer) Abort() {
	w.mu.Lock()
	w.aborted = true
	w.pending = nil

	w.hasWork = false
	if !w.closed {
		w.closed = true
		close(w.notify)
	}
	w.mu.Unlock()

	<-w.done
}

// Close drains any latest pending snapshot and stops the background goroutine, bounded by ctx.
func (w *Writer) Close(ctx context.Context) error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.notify)
	}
	w.mu.Unlock()

	select {
	case <-w.done:
		return w.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *Writer) loop() {
	defer close(w.done)

	for range w.notify {
		w.drainLatest()
	}

	w.drainLatest()
}

func (w *Writer) drainLatest() {
	for {
		w.mu.Lock()
		if w.aborted || !w.hasWork || w.err != nil {
			w.mu.Unlock()
			return
		}

		data := w.pending
		tick := w.tick
		w.pending = nil
		w.hasWork = false
		w.mu.Unlock()

		if err := WriteAtomic(w.dir, data); err != nil {
			w.mu.Lock()
			w.err = err
			w.mu.Unlock()

			return
		}

		w.mu.Lock()
		aborted := w.aborted
		w.mu.Unlock()

		if aborted {
			return
		}

		w.durableTick.Store(uint64(tick))

		select {
		case w.durableCh <- struct{}{}:
		default:
		}

		if w.onDurable != nil {
			w.onDurable(tick)
		}
	}
}
