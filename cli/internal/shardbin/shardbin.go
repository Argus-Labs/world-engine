// Package shardbin runs a shard's own binary from its project. A shard built on the World
// host (server.Main) has modes beside serving: replay, schedule and version. The CLI does not link
// the game: it runs `go run <shard package> <mode> ...` in the project and reads what the mode
// prints, which the server package documents and keeps stable.
package shardbin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// The variables the host reads what `world start` gives a shard from world.toml: the project,
// the shard's instance ID and its tick rate.
const (
	projectEnv  = "WORLD_PROJECT"
	shardIDEnv  = "WORLD_SHARD_ID"
	tickRateEnv = "WORLD_TICK_RATE"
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
	// UnknownKeys holds any unrecognized keys reported while loading world.toml so the
	// command boundary can warn once.
	UnknownKeys []string
}

// DevJournal is the default on-disk journal shared by dev and replay.
func (t Target) DevJournal() string {
	return filepath.Join(t.Dir, "journal", t.Instance)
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
	return resolve(dir, shard, false)
}

// ResolveDev applies project authentication to a serving process, including
// an explicit Go package. Offline commands need no player credentials.
func ResolveDev(dir, shard string) (Target, error) {
	return resolve(dir, shard, true)
}

func resolve(dir, shard string, serving bool) (Target, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Target{}, fmt.Errorf("resolve working directory: %w", err)
	}

	root, err := worldtoml.ProjectDir(dir)
	if err != nil {
		return Target{}, err
	}

	cfg, err := worldtoml.LoadDir(root)
	if err != nil {
		// A shard named as a package needs no world.toml.
		if isPackage(shard) && (!serving || errors.Is(err, os.ErrNotExist)) {
			return Target{Dir: dir, Package: shard}, nil
		}

		if serving {
			return Target{}, fmt.Errorf("failed to load %s: %w", worldtoml.FileName, err)
		}

		return Target{}, fmt.Errorf("failed to load %s (name the shard's Go package to do without it): %w",
			worldtoml.FileName, err)
	}

	target, err := projectTarget(root, shard, cfg)
	if err != nil {
		return Target{}, err
	}

	target.UnknownKeys = cfg.UnknownKeys

	// Go interprets an explicit package path relative to the invocation
	// directory. It still inherits the enclosing project's authentication.
	if target.Instance == "" {
		target.Dir = dir
	}

	// Leave implicit DEV unset. The server restricts that default to loopback.
	if serving && cfg.Auth.Mode == worldtoml.AuthModeArgus {
		for key, value := range cfg.PlayerAuthEnv() {
			name := "WORLD_" + key
			if _, set := os.LookupEnv(name); !set {
				target.Env = append(target.Env, name+"="+value)
			}
		}
	}

	return target, nil
}

func projectTarget(dir, shard string, cfg worldtoml.Config) (Target, error) {
	if shard == "" {
		ids := cfg.ShardIDs()
		if len(ids) != 1 {
			return Target{}, fmt.Errorf("%s declares %d shards (%s): name the one to run",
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

		return Target{}, fmt.Errorf("%q is not a shard of %s (%s) and not a Go package path such as ./shards/game",
			shard, worldtoml.FileName, strings.Join(cfg.ShardIDs(), ", "))
	}

	declared := cfg.Shards[index]

	target := Target{Dir: dir, Package: PackageOf(declared), Project: cfg.Project, Instance: declared.InstanceID}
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

// PackageOf returns the main package of a shard of world.toml: its path, or shards/<id>.
// world.toml validation guarantees shard.Path is a local relative path inside the project.
func PackageOf(shard worldtoml.Shard) string {
	path := shard.Path
	if path == "" {
		path = "shards/" + shard.ID
	}

	path = filepath.ToSlash(filepath.Clean(path))
	if path == "." {
		return "."
	}

	return "./" + path
}

// BuildDev compiles a disposable playtest before stopping the previous one.
// A persistent journal needs the exact go run build that replay uses.
func BuildDev(ctx context.Context, t Target, dir string, stderr io.Writer) (string, error) {
	binary := filepath.Join(dir, "game")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}

	// #nosec G204 -- the project selects the same package as go run.
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binary, "--", t.Package)
	cmd.Dir, cmd.Stderr = t.Dir, stderr
	cmd.WaitDelay = waitDelay
	manageShard(cmd, false)

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		return "", fmt.Errorf("go build %s: %w", t.Package, err)
	}

	// Building a non-main package can succeed but produces an archive.
	if _, err := exec.LookPath(binary); err != nil {
		return "", fmt.Errorf("shard %s must point to a package main", t.Package)
	}

	return binary, nil
}

// Serve runs the playtest built by BuildDev, or go run when binary is empty.
func Serve(ctx context.Context, t Target, binary string, stdout, stderr io.Writer, asJSON bool) error {
	var args []string
	if asJSON {
		args = []string{"--json"}
	}

	if binary == "" {
		return run(ctx, t, stdout, stderr, true, args...)
	}

	// #nosec G204 -- BuildDev produced this executable in our temporary directory.
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.WaitDelay = waitDelay
	// Windows only delivers console interrupts. Keep CommandContext's
	// default kill for restarts of a disposable, directly launched child.
	if runtime.GOOS != "windows" {
		manageShard(cmd, true)
	}

	return execute(ctx, t, cmd, stdout, stderr)
}

// Run runs one mode of the shard binary and waits for it: `go run <package> <mode> <args>` in
// the project directory. What the mode prints goes to stdout as it is printed. What it, and the
// go command building it, write to standard error goes to stderr.
//
// The error is non-nil when the binary did not exit with status 0, and also when it could not be
// built. `go run` exits with status 1 whatever status the binary exited with, so the caller
// reads the mode's answer from what it printed, not from the error.
func Run(ctx context.Context, t Target, stdout, stderr io.Writer, mode string, args ...string) error {
	return run(ctx, t, stdout, stderr, false, append([]string{mode}, args...)...)
}

// Persistent serving, schedule and replay must use exactly the same build. The journal
// verifies the executable hash, including the Go command's link options.
func run(ctx context.Context, t Target, stdout, stderr io.Writer, serving bool, args ...string) error {
	// #nosec G204 -- the package and arguments are selected by this project and its user.
	cmd := exec.CommandContext(ctx, "go", append([]string{"run", t.Package}, args...)...)
	manageShard(cmd, serving)

	if !serving {
		cmd.WaitDelay = waitDelay
	}

	if err := execute(ctx, t, cmd, stdout, stderr); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		mode := "serve"
		if !serving {
			mode = args[0]
		}

		return fmt.Errorf("go run %s %s: %w", t.Package, mode, err)
	}

	return nil
}

func execute(ctx context.Context, t Target, cmd *exec.Cmd, stdout, stderr io.Writer) error {
	cmd.Dir = t.Dir
	cmd.Env = append(cmd.Environ(), t.Env...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	return err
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

// Packages returns the distinct entry points in declaration order. Replicas
// and multiple IDs sharing a directory build the same executable.
func Packages(cfg worldtoml.Config) []string {
	var packages []string

	for _, shard := range cfg.Shards {
		name := PackageOf(shard)
		if !slices.Contains(packages, name) {
			packages = append(packages, name)
		}
	}

	return packages
}

// Patterns returns one generation pattern per distinct shard directory.
func Patterns(cfg worldtoml.Config) []string {
	patterns := Packages(cfg)
	for i, name := range patterns {
		patterns[i] = strings.TrimSuffix(name, "/") + "/..."
	}

	return patterns
}
