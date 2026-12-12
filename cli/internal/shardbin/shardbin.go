// Package shardbin runs a shard's own binary from its project. A shard built on the Cardinal
// host (host.Main) has modes beside serving: replay, schedule and version. The CLI does not link
// the game: it runs `go run <shard package> <mode> ...` in the project and reads what the mode
// prints, which the host package documents and keeps stable.
package shardbin

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rotisserie/eris"

	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

// The variables the host reads what `world start` gives a shard from world.toml: the project,
// the shard's instance ID and its tick rate.
const (
	projectEnv  = "CARDINAL_PROJECT"
	shardIDEnv  = "CARDINAL_SHARD_ID"
	tickRateEnv = "CARDINAL_TICK_RATE"
)

// waitDelay is how long a cancelled run is waited for after the go command was killed.
const waitDelay = 5 * time.Second

// Runner runs one mode of a shard binary. Run is the one the commands use; their tests put a
// function with canned output in its place.
type Runner func(ctx context.Context, t Target, stdout, stderr io.Writer, mode string, args ...string) error

// Target is one shard binary: the Go package of its main, in a project.
type Target struct {
	// Dir is the project directory, which the go command runs in.
	Dir string
	// Package is the shard's main package, as the go command takes it from Dir: "./shards/game".
	Package string
	// Env holds the variables set for the binary on top of the process's environment, as
	// "KEY=value".
	Env []string
	// Project and Instance name the instance of world.toml the shard is, as `world start` runs
	// it: the project's name and the instance's ID. Both are empty for a shard named as a Go
	// package.
	Project  string
	Instance string
}

// Resolve finds the shard binary to run in the project at dir (empty is the current directory).
//
// shard names it: the ID of a shard in the project's world.toml (or of one instance of a pool,
// "game-2"), or a Go package as the go command takes it ("./shards/game"). Empty means the
// project's only shard, and is an error in a project with several.
//
// `world start` serves a shard of world.toml under the project's name, the shard's instance ID
// and the tick_rate world.toml gives it, and a game may build its modules from them (the address
// of another shard of the project, say). The target carries the three in its environment, each
// unless the process's environment sets it already: a mode that builds the shard, replay above
// all, must build it the way it was served. A pool named by its shard ID is its first instance.
// A shard named as a Go package gets none of the three: it is built the way `go run` builds it
// by hand, which is how to replay a journal that a shard run by hand wrote.
func Resolve(dir, shard string) (Target, error) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return Target{}, eris.Wrap(err, "failed to get current directory")
		}

		dir = wd
	}

	cfg, err := worldtoml.LoadDir(dir)
	if err != nil {
		// A shard named as a package needs no world.toml.
		if isPackage(shard) {
			return Target{Dir: dir, Package: shard}, nil
		}

		return Target{}, eris.Wrapf(err, "failed to load %s (name the shard's Go package to do without it)",
			worldtoml.FileName)
	}

	if shard == "" {
		ids := cfg.ShardIDs()
		if len(ids) != 1 {
			return Target{}, eris.Errorf("%s declares %d shards (%s): name the one to run",
				worldtoml.FileName, len(ids), strings.Join(ids, ", "))
		}

		shard = ids[0]
	}

	index := slices.IndexFunc(cfg.Shards, func(s worldtoml.Shard) bool { return s.ID == shard })
	if index < 0 {
		index = slices.IndexFunc(cfg.Shards, func(s worldtoml.Shard) bool { return s.InstanceID == shard })
	}

	if index < 0 {
		if isPackage(shard) {
			return Target{Dir: dir, Package: shard}, nil
		}

		return Target{}, eris.Errorf("%q is not a shard of %s (%s) and not a Go package path such as ./shards/game",
			shard, worldtoml.FileName, strings.Join(cfg.ShardIDs(), ", "))
	}

	declared := cfg.Shards[index]

	target := Target{Dir: dir, Package: packageOf(declared), Project: cfg.Project, Instance: declared.InstanceID}
	target.Env = appendUnlessSet(target.Env, projectEnv, cfg.Project)
	target.Env = appendUnlessSet(target.Env, shardIDEnv, declared.InstanceID)

	if declared.TickRate > 0 {
		target.Env = appendUnlessSet(target.Env, tickRateEnv, strconv.Itoa(int(declared.TickRate)))
	}

	return target, nil
}

// appendUnlessSet adds "key=value" to env unless the process's environment sets the variable, or
// there is no value to give it.
func appendUnlessSet(env []string, key, value string) []string {
	if value == "" || os.Getenv(key) != "" {
		return env
	}

	return append(env, key+"="+value)
}

// isPackage reports whether a shard argument reads as a Go package and not as a shard ID.
func isPackage(shard string) bool {
	return strings.ContainsAny(shard, `/\.`)
}

// packageOf returns the main package of a shard of world.toml: its path, or shards/<id>.
func packageOf(shard worldtoml.Shard) string {
	path := shard.Path
	if path == "" {
		path = "shards/" + shard.ID
	}

	path = filepath.ToSlash(filepath.Clean(path))
	if filepath.IsAbs(path) || strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") {
		return path
	}

	return "./" + path
}

// Run runs one mode of the shard binary and waits for it: `go run <package> <mode> <args>` in
// the project directory. What the mode prints goes to stdout as it is printed. What it, and the
// go command building it, write to standard error goes to stderr.
//
// The error is non-nil when the binary did not exit with status 0, and also when it could not be
// built. `go run` exits with status 1 whatever status the binary exited with, so the caller
// reads the mode's answer from what it printed, not from the error.
func Run(ctx context.Context, t Target, stdout, stderr io.Writer, mode string, args ...string) error {
	// #nosec G204 -- the package and the arguments are the user's own, from the command line
	cmd := exec.CommandContext(ctx, "go", append([]string{"run", t.Package, mode}, args...)...)
	cmd.Dir = t.Dir
	cmd.Env = append(os.Environ(), t.Env...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// A cancelled run kills the go command, not the binary it started, which holds the output
	// open until it ends by itself. The wait gives up on it instead of hanging.
	cmd.WaitDelay = waitDelay

	if err := cmd.Run(); err != nil {
		return eris.Wrapf(err, "go run %s %s", t.Package, mode)
	}

	return nil
}

// Diagnostics returns what a run wrote to standard error, without the line the go command adds
// about the binary's exit status, for an error message.
func Diagnostics(stderr []byte) string {
	lines := bytes.Split(bytes.TrimSpace(stderr), []byte("\n"))
	lines = slices.DeleteFunc(lines, func(line []byte) bool {
		return bytes.HasPrefix(line, []byte("exit status "))
	})

	return string(bytes.TrimSpace(bytes.Join(lines, []byte("\n"))))
}
