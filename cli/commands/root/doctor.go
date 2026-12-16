package root

import (
	"context"
	"encoding/json"
	"fmt"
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
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Hint string `json:"hint,omitempty"`
}

func (c *DoctorCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("doctor-command", nil)

	deps := []dependency.Dependency{dependency.Go, dependency.Git}
	if c.Docker {
		deps = append(deps, dependency.Docker, dependency.DockerDaemon)
	}

	statuses, err := dependency.CheckAll(ctx, deps...)

	results := make([]dependencyResult, len(statuses))
	for i, s := range statuses {
		result := dependencyResult{Name: s.Name, OK: s.Installed}
		if !s.Installed {
			result.Hint = s.Help
		}

		results[i] = result
	}

	if c.JSON {
		if writeErr := json.NewEncoder(os.Stdout).Encode(results); writeErr != nil {
			return writeErr
		}
	} else {
		for _, r := range results {
			if r.OK {
				fmt.Fprintln(os.Stdout, "ok  ", r.Name)
			} else {
				fmt.Fprintln(os.Stdout, "fail", r.Name, "\n"+r.Hint)
			}
		}
	}

	return clierr.NewSilent(err)
}
