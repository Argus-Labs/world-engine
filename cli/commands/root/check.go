package root

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	worldvet "github.com/argus-labs/world-engine/world/vet"
	"github.com/argus-labs/world-engine/world/wiregen"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/generate"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

type CheckCmd struct {
	Dir      string   `help:"Project directory"                                                                  type:"path" placeholder:"DIR"        short:"C"`
	Released []string `help:"Check each wire lock against a released git revision. Repeat for multiple releases"             placeholder:"REV[:PATH]"`
	Race     bool     `help:"Run Go tests with the race detector"`
	JSON     bool     `help:"Print one report including the first failing step"                                                                                 name:"json"`
}

type step struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

func (c *CheckCmd) Run(ctx context.Context) error {
	dir, err := worldtoml.ProjectDir(c.Dir)
	if err != nil {
		return clierr.WithExitCode(err, clierr.ExitUsage)
	}

	c.Dir = dir
	warnCheckUnknownKeys(dir)

	var (
		steps   []step
		failure error
	)

	for _, check := range []struct {
		name string
		run  func(context.Context) (string, error)
	}{
		{"gen", c.checkGeneration},
		{"build", c.checkBuild},
		{"test", c.checkTests},
		{"vet", c.checkDeterminism},
	} {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		detail, err := check.run(ctx)
		if err != nil && detail == "" {
			detail = err.Error()
		}

		steps = append(steps, step{check.name, err == nil, detail})

		if !c.JSON {
			status := "ok"
			if err != nil {
				status = "fail"
			}

			fmt.Fprintf(os.Stdout, "%-4s  %s\n", status, check.name)

			if detail != "" {
				fmt.Fprintln(os.Stdout, detail)
			}
		}

		if err != nil {
			failure = err
			break
		}
	}

	if c.JSON {
		if err := json.NewEncoder(os.Stdout).Encode(steps); err != nil {
			return err
		}
	}

	return clierr.NewSilent(failure)
}

func warnCheckUnknownKeys(dir string) {
	if cfg, err := worldtoml.LoadDir(dir); err == nil {
		worldtoml.WarnUnknownKeys(os.Stderr, cfg.UnknownKeys)
	}
}

func (c *CheckCmd) checkGeneration(ctx context.Context) (string, error) {
	report, err := generate.Run(ctx, generate.Options{Dir: c.Dir, Check: true, Released: c.Released})
	if errors.Is(err, wiregen.ErrRevision) {
		return "", clierr.WithExitCode(err, clierr.ExitUsage)
	}

	if errors.Is(err, generate.ErrDrift) && len(report.Changed) > 0 {
		return strings.Join(report.Changed, "\n") + "\nRun world gen to update generated files.", err
	}

	return strings.Join(report.Notes, "\n"), err
}

// go test links its own entry point. A package can pass all of its tests
// while the executable that world dev would start cannot be built.
func (c *CheckCmd) checkBuild(ctx context.Context) (string, error) {
	cfg, err := worldtoml.LoadDir(c.Dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	packages := shardbin.Packages(cfg)
	if len(packages) == 0 {
		// A package-only project has no declared entry points.
		packages = []string{"./..."}
	} else {
		args := []string{"list", "-find", "-f", `{{if ne .Name "main"}}{{.ImportPath}}{{end}}`, "--"}

		nonMain, err := c.goOutput(ctx, append(args, packages...)...)
		if err != nil {
			return nonMain, err
		}

		if nonMain != "" {
			return "", fmt.Errorf("shard %s in world.toml must point to a package main", nonMain)
		}
	}

	return c.goOutput(ctx, append([]string{"build", "-o", os.DevNull, "--"}, packages...)...)
}

func (c *CheckCmd) checkTests(ctx context.Context) (string, error) {
	args := []string{"test"}
	if c.Race {
		args = append(args, "-race")
	}

	if detail, err := c.goOutput(ctx, append(args, "./...")...); err != nil {
		return detail, err
	}

	if c.Race {
		return "go test -race ./...", nil
	}

	return "", nil
}

// Keep successful list output separate from downloads and warnings on stderr.
func (c *CheckCmd) goOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", args...) // #nosec G204 -- fixed Go subcommands with package arguments.
	cmd.Dir = c.Dir
	out, err := cmd.Output()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		out = append(out, exit.Stderr...)
	}

	return strings.TrimSpace(string(out)), err
}

func (c *CheckCmd) checkDeterminism(ctx context.Context) (string, error) {
	result, err := worldvet.Run(ctx, worldvet.Options{Dir: c.Dir, Enforce: true}, "./...")
	if err != nil {
		return "", clierr.WithExitCode(err, clierr.ExitUsage)
	}

	if err := result.Err(); err != nil {
		var report strings.Builder
		if writeErr := result.WriteReport(&report); writeErr != nil {
			return "", writeErr
		}

		return strings.TrimSpace(report.String()), err
	}

	return "", nil
}
