package snapshot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	json "github.com/goccy/go-json"

	"github.com/argus-labs/world-engine/world"
)

const (
	// HaltFile is the name of the halt record in a snapshot directory.
	HaltFile = "halt.json"
	// MaxHaltsPerSnapshot is how many times a shard may halt from one snapshot before CheckHalt
	// keeps it down.
	MaxHaltsPerSnapshot = 3
)

// CommandSeq names one player command: the sender, the sender's sequence space and the command's
// number in it.
type CommandSeq struct {
	Identity world.Identity `json:"identity"`
	Space    uint64         `json:"space"`
	Seq      uint64         `json:"seq"`
}

// HaltRecord is what a host writes when game code panics, before it exits, so that the restart
// can keep the inputs of the fatal tick from crashing the shard again, and can stop restarting
// from a snapshot whose state itself is poison.
type HaltRecord struct {
	// SnapshotTick is the tick of the snapshot the halted run was restored from, or last wrote.
	SnapshotTick world.TickNum `json:"snapshot_tick"`
	// FatalTick is the tick that panicked.
	FatalTick world.TickNum `json:"fatal_tick"`
	// HaltCount is how many times the shard has halted from SnapshotTick, this time included.
	HaltCount int `json:"halt_count"`
	// CommandSeqs are the player commands of the fatal tick, to answer with CodeInternal.
	CommandSeqs []CommandSeq `json:"command_seqs,omitempty"`
	// LinkMsgIDs are the link messages of the fatal tick, to dead-letter.
	LinkMsgIDs []string `json:"link_msg_ids,omitempty"`
	// Phase is the PanicError's phase.
	Phase string `json:"phase,omitempty"`
	// Panic is the panic value, as text.
	Panic string `json:"panic,omitempty"`
}

// WriteHalt writes rec as dir's halt record, synced to disk, replacing any before it.
func WriteHalt(dir string, rec HaltRecord) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("snapshot: encode halt record: %w", err)
	}

	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}

	noHook := func(string) error { return nil }

	if err := writeFileAtomic(dir, filepath.Join(dir, HaltFile), append(data, '\n'), noHook); err != nil {
		return fmt.Errorf("snapshot: halt record: %w", err)
	}

	return nil
}

// ReadHalt returns dir's halt record, and false when it has none.
func ReadHalt(dir string) (HaltRecord, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, HaltFile))
	if errors.Is(err, fs.ErrNotExist) {
		return HaltRecord{}, false, nil
	}

	if err != nil {
		return HaltRecord{}, false, fmt.Errorf("snapshot: %w", err)
	}

	var rec HaltRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return HaltRecord{}, false, fmt.Errorf("snapshot: %s: %w", HaltFile, err)
	}

	return rec, true, nil
}

// ClearHalt removes dir's halt record, if any, and syncs dir.
func ClearHalt(dir string) error {
	err := os.Remove(filepath.Join(dir, HaltFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("snapshot: clear halt record: %w", err)
	}

	return syncDir(dir)
}

// RecordHalt writes a halt record for a panic: rec.HaltCount is set to one more than the count of
// the record already in dir when that one names the same snapshot tick, and to 1 otherwise. It
// returns the record written.
func RecordHalt(dir string, rec HaltRecord) (HaltRecord, error) {
	prev, ok, err := ReadHalt(dir)
	if err != nil {
		return rec, err
	}

	rec.HaltCount = 1
	if ok && prev.SnapshotTick == rec.SnapshotTick {
		rec.HaltCount = prev.HaltCount + 1
	}

	return rec, WriteHalt(dir, rec)
}

// CheckHalt is the circuit breaker a host runs at boot after choosing the snapshot of tick
// snapshotTick. It returns dir's halt record and true when it names that snapshot, so that the
// host can poison the fatal inputs; when the record has reached maxHalts (MaxHaltsPerSnapshot if
// zero or less), it returns an error wrapping ErrCrashLoop and the host must stay down. A record
// naming another snapshot is stale and ignored: a Writer clears it once a later snapshot is on
// disk.
func CheckHalt(dir string, snapshotTick world.TickNum, maxHalts int) (HaltRecord, bool, error) {
	if maxHalts <= 0 {
		maxHalts = MaxHaltsPerSnapshot
	}

	rec, ok, err := ReadHalt(dir)
	if err != nil || !ok || rec.SnapshotTick != snapshotTick {
		return HaltRecord{}, false, err
	}

	if rec.HaltCount >= maxHalts {
		return rec, true, fmt.Errorf("%w: %d halts from the snapshot of tick %d, the last at tick %d in %q: %s",
			ErrCrashLoop, rec.HaltCount, rec.SnapshotTick, rec.FatalTick, rec.Phase, rec.Panic)
	}

	return rec, true, nil
}
