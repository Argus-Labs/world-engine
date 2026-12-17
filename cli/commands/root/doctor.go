package root

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/dependency"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

type DoctorCmd struct {
	Docker bool `help:"Also check Docker and its daemon for world start"`
	JSON   bool `help:"Print dependency results as JSON"                 name:"json"`
}

type dependencyResult struct {
	Name     string `json:"name"`
	OK       bool   `json:"ok"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Hint     string `json:"hint,omitempty"`
}

func (c *DoctorCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("doctor-command", nil)

	deps := []dependency.Dependency{dependency.Go, dependency.Git}
	if c.Docker {
		deps = append(deps, dependency.Docker, dependency.DockerDaemon)
	}

	return runDoctor(ctx, os.Stdout, c.JSON, deps...)
}

func runDoctor(ctx context.Context, out io.Writer, jsonOut bool, deps ...dependency.Dependency) error {
	statuses, err := dependency.CheckAll(ctx, deps...)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	results := make([]dependencyResult, len(statuses))
	for i, s := range statuses {
		results[i] = dependencyResult{
			Name:     s.Name,
			OK:       s.Installed,
			TimedOut: s.TimedOut(),
			Hint:     s.Hint(),
		}
	}

	if jsonOut {
		if writeErr := json.NewEncoder(out).Encode(results); writeErr != nil {
			return writeErr
		}
	} else {
		for _, r := range results {
			if r.OK {
				fmt.Fprintln(out, "ok  ", r.Name)
			} else {
				fmt.Fprintln(out, "fail", r.Name, "\n"+r.Hint)
			}
		}
	}

	return clierr.NewSilent(err)
}
