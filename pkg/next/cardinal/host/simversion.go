package host

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// executableHash is the SHA-256 of the image the process runs. It is read once: the image does not
// change while the process runs, and a test process starts many hosts.
//
//nolint:gochecknoglobals // one value per process, read on first use
var executableHash = sync.OnceValues(hashExecutable)

func hashExecutable() ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte

	exe, err := openExecutable()
	if err != nil {
		return sum, err
	}

	defer func() { _ = exe.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, exe); err != nil {
		return sum, fmt.Errorf("read the executable: %w", err)
	}

	h.Sum(sum[:0])

	return sum, nil
}

// openExecutable opens the image the process runs. On Linux that is /proc/self/exe, which stays the
// running image after a rebuild replaces the file at its path; elsewhere it is the file at that
// path.
func openExecutable() (*os.File, error) {
	if exe, err := os.Open("/proc/self/exe"); err == nil {
		return exe, nil
	}

	path, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the executable: %w", err)
	}

	exe, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open the executable: %w", err)
	}

	return exe, nil
}

// simVersion returns the simulation version of a shard built from opts: opts.SimVersion when it
// is set, and otherwise the SHA-256 of the running executable's hash and the journal's config
// hash. The executable holds the code of every system; the config hash adds the module
// configuration and the outbox limits, which the environment can change without a rebuild.
func simVersion(opts *Options, shard *cardinal.Shard) ([sha256.Size]byte, error) {
	if opts.SimVersion != [sha256.Size]byte{} {
		return opts.SimVersion, nil
	}

	exe, err := executableHash()
	if err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("host: derive the simulation version: %w", err)
	}

	config := journal.ConfigHash(shard, opts.moduleConfig())

	h := sha256.New()
	h.Write([]byte("cardinal simulation version\x00"))
	h.Write(exe[:])
	h.Write(config[:])

	var version [sha256.Size]byte

	h.Sum(version[:0])

	return version, nil
}
