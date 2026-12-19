package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	devPollInterval = 300 * time.Millisecond
	devReadyTimeout = 10 * time.Second
	devStopTimeout  = 5 * time.Second
)

type devOptions struct {
	pkg         string
	dir         string
	addr        string
	adminAddr   string
	schemaPath  string
	tsOut       string
	csOut       string
	csNamespace string
	csClass     string
	watch       bool
}

func runDev(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var opts devOptions

	fs := flag.NewFlagSet("world dev", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.pkg, "pkg", ".", "Go main package of the shard")
	fs.StringVar(&opts.dir, "dir", ".", "directory to watch for Go source changes")
	fs.StringVar(&opts.addr, "addr", ":8080", "public shard address")
	fs.StringVar(&opts.adminAddr, "admin-addr", "127.0.0.1:8081", "admin HTTP address")
	fs.StringVar(&opts.schemaPath, "schema", "", "optional schema.json path to sync on reload")
	fs.StringVar(&opts.tsOut, "ts", "", "optional game.gen.ts path to auto-regen on reload")
	fs.StringVar(&opts.csOut, "cs", "", "optional Game.g.cs path to auto-regen on reload")
	fs.StringVar(&opts.csNamespace, "cs-namespace", "WorldGame", "C# namespace")
	fs.StringVar(&opts.csClass, "cs-class", "Game", "C# class prefix")
	fs.BoolVar(&opts.watch, "watch", true, "watch .go files and rebuild automatically")

	if err := fs.Parse(args); err != nil {
		return errUsage
	}

	tmpDir, err := os.MkdirTemp("", "world-dev-*")
	if err != nil {
		return fmt.Errorf("create temp build dir: %w", err)
	}

	defer func() { _ = os.RemoveAll(tmpDir) }()

	binPath := filepath.Join(tmpDir, "shard")

	proc, err := startDevShard(ctx, opts, binPath, stdout, stderr)
	if err != nil {
		return err
	}

	defer stopProcess(proc)

	if !opts.watch {
		return waitContextOrProc(ctx, proc)
	}

	return watchLoop(ctx, opts, binPath, proc, stdout, stderr)
}

func watchLoop(
	ctx context.Context,
	opts devOptions,
	binPath string,
	proc *exec.Cmd,
	stdout, stderr io.Writer,
) error {
	prevSnap := scanGoFiles(opts.dir)

	ticker := time.NewTicker(devPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			stopProcess(proc)
			return nil
		case <-ticker.C:
			nextSnap := scanGoFiles(opts.dir)
			if snapshotsEqual(prevSnap, nextSnap) {
				continue
			}

			prevSnap = nextSnap

			fmt.Fprintln(stdout, "[world dev] change detected; rebuilding...")

			stopProcess(proc)

			nextProc, err := startDevShard(ctx, opts, binPath, stdout, stderr)
			if err != nil {
				fmt.Fprintf(stderr, "[world dev] rebuild failed: %v\n", err)

				proc = nil

				continue
			}

			proc = nextProc
		}
	}
}

func startDevShard(
	ctx context.Context,
	opts devOptions,
	binPath string,
	stdout, stderr io.Writer,
) (*exec.Cmd, error) {
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, opts.pkg)
	buildCmd.Dir = opts.dir
	buildCmd.Stdout = stdout
	buildCmd.Stderr = stderr

	if err := buildCmd.Run(); err != nil {
		return nil, fmt.Errorf("go build %s: %w", opts.pkg, err)
	}

	args := []string{"--dev", "--addr", opts.addr, "--admin-addr", opts.adminAddr}
	if opts.schemaPath != "" {
		if _, err := os.Stat(opts.schemaPath); err == nil {
			args = append(args, "--schema", opts.schemaPath)
		}
	}

	proc := exec.CommandContext(ctx, binPath, args...)
	proc.Dir = opts.dir
	proc.Stdout = stdout
	proc.Stderr = stderr

	if err := proc.Start(); err != nil {
		return nil, fmt.Errorf("start shard: %w", err)
	}

	if opts.schemaPath != "" || opts.tsOut != "" || opts.csOut != "" {
		schemaURL := "http://" + normalizeClientAddr(opts.adminAddr) + "/schema"
		if err := waitReady(ctx, schemaURL); err != nil {
			fmt.Fprintf(stderr, "[world dev] wait /schema: %v\n", err)
			return proc, nil
		}

		gOpts := genOptions{
			from:        schemaURL,
			schemaPath:  opts.schemaPath,
			tsOut:       opts.tsOut,
			csOut:       opts.csOut,
			csNamespace: opts.csNamespace,
			csClass:     opts.csClass,
		}
		if err := executeGen(ctx, gOpts, stdout); err != nil {
			fmt.Fprintf(stderr, "[world dev] auto-gen failed: %v\n", err)
		}
	}

	return proc, nil
}

func waitReady(ctx context.Context, url string) error {
	deadline := time.Now().Add(devReadyTimeout)

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}

		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	return fmt.Errorf("timed out waiting for %s", url)
}

func stopProcess(proc *exec.Cmd) {
	if proc == nil || proc.Process == nil {
		return
	}

	_ = proc.Process.Signal(syscall.SIGINT)

	done := make(chan struct{})

	go func() {
		_ = proc.Wait()

		close(done)
	}()

	select {
	case <-done:
	case <-time.After(devStopTimeout):
		_ = proc.Process.Kill()

		<-done
	}
}

func waitContextOrProc(ctx context.Context, proc *exec.Cmd) error {
	done := make(chan error, 1)

	go func() { done <- proc.Wait() }()

	select {
	case <-ctx.Done():
		stopProcess(proc)
		return nil
	case err := <-done:
		return err
	}
}

func normalizeClientAddr(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "127.0.0.1" + addr
	}

	return addr
}

func scanGoFiles(root string) map[string]int64 {
	snap := make(map[string]int64)

	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return filepath.SkipDir
		}

		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "dist" || name == "bin" || name == "obj" {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(d.Name(), ".go") && d.Name() != "go.mod" {
			return nil
		}

		if info, statErr := d.Info(); statErr == nil && !errors.Is(statErr, os.ErrNotExist) {
			snap[path] = info.ModTime().UnixNano()
		}

		return nil
	})

	return snap
}

func snapshotsEqual(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}

	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}

	return true
}
