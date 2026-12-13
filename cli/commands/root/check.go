package root

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	worldvet "github.com/argus-labs/world-engine/pkg/world/vet"

	pkgerrors "github.com/argus-labs/world-engine/cli/internal/errors"
	"github.com/argus-labs/world-engine/cli/pkg/generate"
)

type CheckCmd struct {
	JSON bool `name:"json" help:"Print one report including the first failing step"`
}

type step struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

func (c *CheckCmd) Run(ctx context.Context) error {
	var (
		steps   []step
		failure error
	)

	for _, check := range []struct {
		name string
		run  func(context.Context) (string, error)
	}{
		{"gen", checkGeneration},
		{"test", checkTests},
		{"vet", checkDeterminism},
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

	return pkgerrors.NewSilent(failure)
}

func checkGeneration(ctx context.Context) (string, error) {
	report, err := generate.Run(ctx, generate.Options{Check: true})
	if errors.Is(err, generate.ErrDrift) && len(report.Changed) > 0 {
		return strings.Join(report.Changed, "\n") + "\nRun world gen to update generated files.", err
	}

	return "", err
}

func checkTests(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "go", "test", "./...").CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(out)), err
	}

	return "", nil
}

func checkDeterminism(ctx context.Context) (string, error) {
	result, err := worldvet.Run(ctx, worldvet.Options{Enforce: true}, "./...")
	if err != nil {
		return "", pkgerrors.WithExitCode(err, pkgerrors.ExitUsage)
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
