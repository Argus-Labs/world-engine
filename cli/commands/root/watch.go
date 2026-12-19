package root

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/generate"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// Watch a declared project. A package argument alone cannot tell us which
// generation roots, client destinations and shared game packages to follow.
func (c *DevCmd) watch(ctx context.Context, target shardbin.Target) (runErr error) {
	if target.Instance == "" {
		return clierr.WithExitCode(
			errors.New("--watch needs a shard from world.toml, not a Go package"),
			clierr.ExitUsage,
		)
	}

	fmt.Fprintln(os.Stderr, "Watching Go files and world.toml. Each restart begins a fresh playtest.")

	var live playtest
	defer func() { runErr = clierr.JoinFailures(runErr, live.stop()) }()

	for ctx.Err() == nil {
		before, err := watchFiles(target.Dir)
		if err != nil {
			return err
		}

		if !c.JSON {
			fmt.Fprintln(os.Stderr, "Building", target.Instance)
		}

		buildErr := c.rebuild(ctx, target.Dir, before.game, &live)
		if buildErr != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "Build failed:", buildErr)

			if live.done != nil {
				fmt.Fprintln(os.Stderr, "The last successful build is still running.")
			}

			fmt.Fprintln(os.Stderr, "Waiting for edits.")
		}

		if err := waitForEdit(ctx, target.Dir, before, live.done, buildErr != nil); err != nil {
			return err
		}
	}

	return ctx.Err()
}

type playtest struct {
	dir    string
	cancel context.CancelFunc
	done   chan error
}

func (p *playtest) stop() error {
	if p.cancel == nil {
		return nil
	}

	p.cancel()

	exit := <-p.done // release both listeners before starting the next build
	if errors.Is(exit, context.Canceled) {
		exit = nil
	}

	err := os.RemoveAll(p.dir)
	*p = playtest{}

	return errors.Join(exit, err)
}

func (c *DevCmd) rebuild(ctx context.Context, root string, before sources, live *playtest) (buildErr error) {
	target, err := shardbin.ResolveDev(root, c.Shard)
	if err != nil {
		return err
	}

	report, err := generate.Run(ctx, generate.Options{Dir: root})
	if err != nil {
		return err
	}

	// A manual world gen (e.g. to record a rename) should trigger a retry.
	// Do not restart twice for a lock we just wrote ourselves.
	for _, name := range report.Changed {
		if filepath.Base(name) == wire.LockFileName {
			if err := before.record(name); err != nil {
				return err
			}
		}
	}

	dir, err := os.MkdirTemp("", "world-dev-*")
	if err != nil {
		return err
	}
	defer func() {
		if buildErr != nil {
			buildErr = clierr.JoinFailures(buildErr, os.RemoveAll(dir))
		}
	}()

	binary, err := shardbin.BuildDev(ctx, target, dir, os.Stderr)
	if err != nil {
		return err
	}

	// A second save while Go was linking can already have superseded this
	// build. Keep the current playtest until that save has had its turn.
	after, err := watchFiles(root)
	if err != nil {
		return err
	}

	if !maps.Equal(before, after.game) || ctx.Err() != nil {
		return os.RemoveAll(dir)
	}

	if err := live.stop(); err != nil {
		return err
	}

	serveCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)

	*live = playtest{dir, cancel, done}
	go func() {
		defer close(done)

		done <- c.serve(serveCtx, target, filepath.Join(dir, "snapshots"), binary)
	}()

	return nil
}

// Poll only server inputs. Waiting for a stable sample coalesces editor
// renames and multi-file saves. Compare against the sample from before the
// build, so a save made while Go was linking never gets lost.
func waitForEdit(ctx context.Context, root string, before watchInputs, done <-chan error, retry bool) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	changed := false

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			if ctx.Err() != nil {
				return ctx.Err()
			}

			if err == nil {
				return errors.New("the watched server stopped")
			}

			return err
		case <-ticker.C:
			next, err := watchFiles(root)
			if err != nil {
				return err
			}

			if !before.same(next, retry) {
				changed, before = true, next
			} else if changed {
				return nil
			}
		}
	}
}

type stamp struct {
	time time.Time
	size int64
}

type sources map[string]stamp

func (s sources) record(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		delete(s, path)
		return nil
	}

	if err != nil {
		return err
	}

	s[path] = stamp{info.ModTime(), info.Size()}

	return nil
}

type watchInputs struct {
	game, tests sources
}

// Test-only edits leave a healthy game alone. Go still reads package declarations
// in test files, so a malformed one can block a build until it is corrected.
func (s watchInputs) same(other watchInputs, retry bool) bool {
	return maps.Equal(s.game, other.game) && (!retry || maps.Equal(s.tests, other.tests))
}

func watchFiles(root string) (watchInputs, error) {
	files := watchInputs{game: make(sources), tests: make(sources)}

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if path != root && errors.Is(err, fs.ErrNotExist) {
			return nil // A concurrent rename should not hide the rest of the project.
		}

		if err != nil || path == root {
			return err
		}

		name := d.Name()
		if d.IsDir() {
			if skipWatchDir(root, path, name) {
				return filepath.SkipDir
			}

			return nil
		}

		return files.classify(path, d, name)
	})
	if err != nil {
		return watchInputs{}, fmt.Errorf("watch project: %w", err)
	}

	return files, nil
}

func skipWatchDir(root, path, name string) bool {
	return strings.HasPrefix(name, ".") ||
		name == "vendor" ||
		name == "node_modules" ||
		name == "snapshots" ||
		name == "testdata" ||
		path == filepath.Join(root, "client")
}

func (s watchInputs) classify(path string, d fs.DirEntry, name string) error {
	if !d.Type().IsRegular() || strings.HasPrefix(name, ".") {
		return nil
	}

	if strings.HasSuffix(name, "_test.go") {
		return s.tests.record(path)
	}

	if isWatchedGameFile(name) {
		return s.game.record(path)
	}

	return nil
}

func isWatchedGameFile(name string) bool {
	if strings.HasSuffix(name, ".go") && name != wiregen.GenFileName {
		return true
	}

	switch name {
	case wire.LockFileName, worldtoml.FileName, "go.mod", "go.sum", "go.work", "go.work.sum":
		return true
	default:
		return false
	}
}
