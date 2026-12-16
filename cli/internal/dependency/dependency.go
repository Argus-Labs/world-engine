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
		Name:       "Go",
		CmdFactory: func(ctx context.Context) *exec.Cmd { return exec.CommandContext(ctx, "go", "version") },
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
}

// Status pairs a Dependency with whether its check succeeded.
type Status struct {
	Dependency

	Installed bool
}

func (d Dependency) Check(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	if err := d.CmdFactory(checkCtx).Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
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

		errs = append(errs, dep.Check(ctx))
	}

	return errors.Join(errs...)
}

// CheckAll checks every dependency and returns per-dependency status alongside the joined error.
func CheckAll(ctx context.Context, deps ...Dependency) ([]Status, error) {
	statuses := make([]Status, 0, len(deps))

	var errs error

	for _, dep := range deps {
		err := dep.Check(ctx)
		statuses = append(statuses, Status{
			Dependency: dep,
			Installed:  err == nil,
		})
		errs = errors.Join(errs, err)
	}

	return statuses, errs
}
