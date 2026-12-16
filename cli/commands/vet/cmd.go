// Package vet implements `world vet`: it checks a game's simulation packages against the
// determinism rules, with the analyzers of world/vet.
package vet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	worldvet "github.com/argus-labs/world-engine/world/vet"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// ErrFindings is returned by `world vet --enforce` when the packages break a determinism rule.
// The report has been printed by then.
var ErrFindings = errors.New("world vet: the packages break the determinism rules")

// Cmd is the `world vet` command.
//
// Exit status: 0 when the packages are clean, and also when they are not and the run only
// reports, which is the default; 1 when --enforce is given and there are findings; 2 when the
// check could not be made (a pattern matches nothing, a package does not compile).
type Cmd struct {
	Packages []string `arg:"" optional:"" help:"Go packages the simulation is built from, as 'go list' takes them (default: ./...). Test files are never analyzed."`
	JSON     bool     `                   help:"Print the result as JSON instead of the report"                                                                     name:"json"`
	Enforce  bool     `                   help:"Exit with status 1 when there are findings (default: report only, and exit 0)"`
	Dir      string   `                   help:"Run in this directory instead of the current one"                                                                               type:"path" placeholder:"DIR" short:"C"`
}

// Run checks the packages and prints the report.
func (c *Cmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("vet-command", map[string]any{
		"enforce": c.Enforce,
		"json":    c.JSON,
	})

	return c.run(ctx, os.Stdout)
}

// run is Run with the place the report goes.
func (c *Cmd) run(ctx context.Context, stdout io.Writer) error {
	dir, patterns := c.Dir, c.Packages
	if len(patterns) == 0 {
		root, err := worldtoml.ProjectDir(dir)
		if err != nil {
			return clierr.WithExitCode(err, clierr.ExitUsage)
		}

		dir, patterns = root, []string{"./..."}
	}

	result, err := worldvet.Run(ctx, worldvet.Options{Dir: dir, Enforce: c.Enforce}, patterns...)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return clierr.WithExitCode(fmt.Errorf("world vet could not check the packages: %w", err), clierr.ExitUsage)
	}

	if c.JSON {
		err = writeJSON(stdout, result)
	} else {
		err = result.WriteReport(stdout)
	}

	if err != nil {
		return clierr.WithExitCode(fmt.Errorf("world vet could not print its result: %w", err), clierr.ExitUsage)
	}

	if result.Err() != nil {
		// The findings are on standard output already: main prints nothing more.
		return clierr.WithExitCode(
			clierr.NewSilent(fmt.Errorf("%w: %d findings", ErrFindings, len(result.Findings))),
			clierr.ExitFailed,
		)
	}

	return nil
}

// Report is what `world vet --json` prints. Its fields are stable: tools read them.
type Report struct {
	// Dir is the directory the run was made in. Every file path is relative to it when the file
	// is under it.
	Dir string `json:"dir"`
	// Enforce is set when findings fail the run.
	Enforce bool `json:"enforce"`
	// Packages are the import paths that were checked.
	Packages []string `json:"packages"`
	// Checks are the names of the checks that ran, in report order. A rule that is not here was
	// not checked.
	Checks []string `json:"checks"`
	// Builds are the build selections the source analyzers checked, as GOOS/GOARCH. A file no
	// build includes was not checked.
	Builds []string `json:"builds"`
	// Counts holds the number of findings of every rule, zero included.
	Counts map[string]int `json:"counts"`
	// Total is the number of findings.
	Total    int       `json:"total"`
	Findings []Finding `json:"findings"`
}

// Finding is one violation of a determinism rule.
type Finding struct {
	Rule string `json:"rule"`
	File string `json:"file"`
	// Line and Column are counted from 1. A finding about a whole file has neither: the fields are
	// then zero.
	Line       int    `json:"line"`
	Column     int    `json:"column"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion,omitempty"`
}

// rules lists every rule a finding can have, in the report's order.
func rules() []string {
	return []string{
		worldvet.RuleAssembly, worldvet.RuleMapRange, worldvet.RuleNondet, worldvet.RuleSysState,
		worldvet.RuleDirective,
	}
}

func newReport(result *worldvet.Result) Report {
	relative := func(name string) string {
		if rel, err := filepath.Rel(result.Dir, name); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(rel)
		}

		return name
	}

	report := Report{
		Dir:      result.Dir,
		Enforce:  result.Enforce,
		Packages: append([]string{}, result.Packages...),
		Checks:   append([]string{}, result.Checks...),
		Builds:   append([]string{}, result.Builds...),
		Counts:   make(map[string]int, len(rules())),
		Total:    len(result.Findings),
		Findings: make([]Finding, 0, len(result.Findings)),
	}

	for _, rule := range rules() {
		report.Counts[rule] = result.Count(rule)
	}

	for _, f := range result.Findings {
		report.Findings = append(report.Findings, Finding{
			Rule: f.Rule, File: relative(f.Pos.Filename), Line: f.Pos.Line, Column: f.Pos.Column,
			Message: f.Message, Suggestion: f.Suggestion,
		})
	}

	return report
}

func writeJSON(w io.Writer, result *worldvet.Result) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")

	if err := enc.Encode(newReport(result)); err != nil {
		return fmt.Errorf("encode the result: %w", err)
	}

	return nil
}
