package server

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/goccy/go-json"
)

// metaFileName is the file in the snapshot directory that holds what the host must remember across
// restarts and the snapshots themselves do not record.
const metaFileName = "host.json"

// metaVersion is the layout of the file.
const metaVersion = 1

// errNoMeta reports a snapshot directory that holds snapshots and no host.json.
var errNoMeta = errors.New("host: the snapshot directory has snapshots but no " + metaFileName)

// meta is the content of host.json. The numbers are written as strings: a 64-bit number does not
// survive tools that read JSON numbers as floats.
type meta struct {
	Version int `json:"version"`
	// Genesis is the simulated time of tick 0, in Unix nanoseconds. A snapshot history has one for
	// its whole life.
	Genesis int64 `json:"genesis_unix_nano,string"`
	// History names this shard's durable history to its peers. It is drawn at random when a
	// snapshot directory starts fresh and never changes after: a directory that was wiped and
	// started again is another history, whose messages a peer must not take for repeats of the
	// first one's.
	History uint64 `json:"history,string"`
	// StreamEpoch is the stream epoch of the newest start. Each start takes a higher one, used by
	// clients to detect restarts and by outboxes to mint monotonic OutboxIDs.
	StreamEpoch uint64 `json:"stream_epoch,string"`
	// NextSpace is the lowest sequence space number the host has not reserved for its session
	// service: every number below it may have been told to a client, and is never handed out
	// again. Like the stream epoch it only grows, across wipes of the directory too.
	NextSpace uint64 `json:"next_space,string,omitempty"`
}

// spaceBlock is how many sequence space numbers the host reserves at a time. A number is used
// up by every client instance that starts, and a reservation is one write of host.json, so the
// block is large enough for the write to be rare and small enough that a shard that is started
// again and again does not run out: the numbers end at 1<<31, which is half a million blocks.
const spaceBlock = 4096

// readMeta reads dir's host.json. It reports false when there is none.
func readMeta(dir string) (meta, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, metaFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return meta{}, false, nil
	}

	if err != nil {
		return meta{}, false, fmt.Errorf("host: read %s: %w", metaFileName, err)
	}

	var m meta
	if err := json.Unmarshal(data, &m); err != nil {
		return meta{}, false, fmt.Errorf("host: %s does not parse: %w", metaFileName, err)
	}

	if m.Version != metaVersion {
		return meta{}, false, fmt.Errorf(
			"host: %s has version %d, and this build reads %d",
			metaFileName,
			m.Version,
			metaVersion,
		)
	}

	if m.History == 0 {
		return meta{}, false, fmt.Errorf("host: %s names no history", metaFileName)
	}

	return m, true, nil
}

// writeMeta replaces dir's host.json atomically and syncs both file and directory. After a crash a
// reader finds the old file or the new one.
func writeMeta(dir string, m meta) error {
	m.Version = metaVersion

	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("host: encode %s: %w", metaFileName, err)
	}

	path := filepath.Join(dir, metaFileName)
	// Not ".tmp": snapshot.NewWriter removes leftover *.tmp files when opening the directory.
	next := path + ".new"

	if err := writeSynced(next, append(data, '\n')); err != nil {
		return err
	}

	if err := os.Rename(next, path); err != nil {
		return fmt.Errorf("host: replace %s: %w", metaFileName, err)
	}

	return syncDir(dir)
}

func writeSynced(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("host: write %s: %w", metaFileName, err)
	}

	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}

	if closeErr := file.Close(); err == nil {
		err = closeErr
	}

	if err != nil {
		return fmt.Errorf("host: write %s: %w", metaFileName, err)
	}

	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("host: sync the snapshot directory: %w", err)
	}

	err = d.Sync()

	if closeErr := d.Close(); err == nil {
		err = closeErr
	}

	if err != nil {
		return fmt.Errorf("host: sync the snapshot directory: %w", err)
	}

	return nil
}

// newHistory draws the name of a new history: any 64-bit number but zero.
func newHistory() (uint64, error) {
	var buf [8]byte

	for {
		if _, err := rand.Read(buf[:]); err != nil {
			return 0, fmt.Errorf("host: draw a history: %w", err)
		}

		if history := binary.LittleEndian.Uint64(buf[:]); history != 0 {
			return history, nil
		}
	}
}

// nextStreamEpoch returns a stream epoch for a start: the clock, in microseconds, so that epochs
// say when a start happened, and in any case above the last one, whatever the clock says.
func nextStreamEpoch(last uint64, now time.Time) uint64 {
	epoch := uint64(max(now.UnixMicro(), 1))

	return max(epoch, last+1)
}
