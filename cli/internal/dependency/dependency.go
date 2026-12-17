package dependency

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

// checkTimeout bounds any single dependency probe so a stalled daemon (for
// example `docker info` against a hung Docker Desktop) cannot block CLI startup.
const checkTimeout = 10 * time.Second

// CmdFactory creates a new [exec.Cmd] scoped to ctx for each check.
// This is necessary because [exec.Cmd] can only be Run() once.
type CmdFactory func(ctx context.Context) *exec.Cmd

//nolint:gochecknoglobals // Predefined dependencies
var (
	Git = Dependency{
		Name:       "Git",
		CmdFactory: func(ctx context.Context) *exec.Cmd { return exec.CommandContext(ctx, "git", "--version") },
		Help: `Git is required to clone the starter-game-template.
Learn how to install Git: https://github.com/git-guides/install-git`,
	}
	Go = Dependency{
		Name: "Go",
		CmdFactory: func(ctx context.Context) *exec.Cmd {
			cmd := exec.CommandContext(ctx, "go", "version")
			// Never trigger an automatic Go toolchain download during a fast version probe.
			cmd.Env = append(cmd.Environ(), "GOTOOLCHAIN=local")

			return cmd
		},
		Help: `Go is required to build and run World Engine game shards.
Learn how to install Go: https://go.dev/doc/install`,
	}
	Docker = Dependency{
		Name:       "Docker",
		CmdFactory: func(ctx context.Context) *exec.Cmd { return exec.CommandContext(ctx, "docker", "--version") },
		Help: `Docker is required to build and run World Engine game shards.
Learn how to install Docker: https://docs.docker.com/engine/install/`,
	}
	DockerDaemon = Dependency{
		Name:       "Docker daemon is running",
		CmdFactory: func(ctx context.Context) *exec.Cmd { return exec.CommandContext(ctx, "docker", "info") },
		Help: `Docker daemon needs to be running.
If you use Docker Desktop, make sure that you have ran it`,
	}
)

type Dependency struct {
	Name       string
	CmdFactory CmdFactory
	Help       string
	// Timeout overrides the default probe timeout when positive.
	Timeout time.Duration
}

func (d Dependency) timeout() time.Duration {
	if d.Timeout > 0 {
		return d.Timeout
	}

	return checkTimeout
}

// Status pairs a Dependency with whether its check succeeded and any failure error.
type Status struct {
	Dependency

	Installed bool
	Err       error
}

// TimedOut reports whether the dependency probe exceeded its internal timeout.
func (s Status) TimedOut() bool {
	return errors.Is(s.Err, context.DeadlineExceeded)
}

// Hint returns user-facing guidance for a failed dependency check. When the probe
// timed out it explains the timeout rather than telling the user to install the tool.
func (s Status) Hint() string {
	if s.Installed {
		return ""
	}

	if s.TimedOut() {
		return fmt.Sprintf("Check for %s timed out after %s; verify it is responsive and not stalled.",
			s.Name, s.timeout())
	}

	return s.Help
}

func (d Dependency) Check(ctx context.Context) error {
	return d.checkWithTimeout(ctx, d.timeout())
}

func (d Dependency) checkWithTimeout(ctx context.Context, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := d.CmdFactory(checkCtx).Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if checkCtx.Err() != nil {
			return fmt.Errorf("dependency check for %q timed out: %w", d.Name, checkCtx.Err())
		}

		return fmt.Errorf("dependency check for %q failed: %w", d.Name, err)
	}

	return nil
}

func Check(ctx context.Context, deps ...Dependency) error {
	errs := make([]error, 0, len(deps))
	for _, dep := range deps {
		if err := ctx.Err(); err != nil {
			return err
		}

		err := dep.Check(ctx)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}

		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

// CheckAll checks every dependency and returns per-dependency status alongside the joined error.
// If ctx is canceled or its deadline expires, CheckAll stops immediately and returns the statuses
// collected so far along with ctx.Err().
func CheckAll(ctx context.Context, deps ...Dependency) ([]Status, error) {
	statuses := make([]Status, 0, len(deps))

	var errs error

	for _, dep := range deps {
		if err := ctx.Err(); err != nil {
			return statuses, err
		}

		err := dep.Check(ctx)
		if err != nil && ctx.Err() != nil {
			return statuses, ctx.Err()
		}

		statuses = append(statuses, Status{
			Dependency: dep,
			Installed:  err == nil,
			Err:        err,
		})
		errs = errors.Join(errs, err)
	}

	return statuses, errs
}
