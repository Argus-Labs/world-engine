// Package vet implements `world vet`: it checks a game's simulation packages against the
// determinism rules, with the analyzers and the assembly scan of pkg/next/cardinal/vet.
package vet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/rotisserie/eris"

	cardinalvet "github.com/argus-labs/world-engine/pkg/next/cardinal/vet"

	pkgerrors "github.com/argus-labs/world-engine/cli/internal/errors"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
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
	NoScan   bool     `                   help:"Skip the assembly scan for fused multiply-adds and run the source analyzers only"                                   name:"no-scan"`
	Tests    bool     `                   help:"Extend the assembly scan to every package's test binary"`
	PGO      string   `                   help:"Repeat every scan build with this CPU profile"                                                                      name:"pgo"     type:"path" placeholder:"PROFILE"`
	Dir      string   `                   help:"Run in this directory instead of the current one"                                                                                  type:"path" placeholder:"DIR"     short:"C"`
}

// Run checks the packages and prints the report.
func (c *Cmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("vet-command", map[string]any{
		"enforce": c.Enforce,
		"json":    c.JSON,
		"no_scan": c.NoScan,
	})

	return c.run(ctx, os.Stdout)
}

// run is Run with the place the report goes.
func (c *Cmd) run(ctx context.Context, stdout io.Writer) error {
	patterns := c.Packages
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}

	result, err := cardinalvet.Run(ctx, cardinalvet.Options{
		Dir:      c.Dir,
		Enforce:  c.Enforce,
		SkipScan: c.NoScan,
		Tests:    c.Tests,
		PGO:      c.PGO,
	}, patterns...)
	if err != nil {
		return pkgerrors.WithExitCode(eris.Wrap(err, "world vet could not check the packages"), pkgerrors.ExitUsage)
	}

	if c.JSON {
		err = writeJSON(stdout, result)
	} else {
		err = result.WriteReport(stdout)
	}

	if err != nil {
		return pkgerrors.WithExitCode(eris.Wrap(err, "world vet could not print its result"), pkgerrors.ExitUsage)
	}

	if result.Err() != nil {
		// The findings are on standard output already: main prints nothing more.
		return pkgerrors.WithExitCode(
			pkgerrors.NewSilent(fmt.Errorf("%w: %d findings", ErrFindings, len(result.Findings))),
			pkgerrors.ExitFailed,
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
	// Checks are the names of the checks that ran, in report order: every rule, less fma when the
	// scan was skipped. A rule that is not here was not checked.
	Checks []string `json:"checks"`
	// Builds are the build selections the source analyzers checked, as GOOS/GOARCH with the
	// GOAMD64 level when there is one. A file no build includes was not checked.
	Builds []string `json:"builds"`
	// Targets are the targets the assembly scan compiled for. Empty when the scan was skipped.
	Targets []string `json:"targets"`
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
	// Line and Column are counted from 1. A finding of the assembly scan has no column, and one
	// about a whole file has no line: the field is then zero.
	Line       int    `json:"line"`
	Column     int    `json:"column"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion,omitempty"`
	// Sites are the instructions behind a finding of the assembly scan.
	Sites []Site `json:"sites,omitempty"`
}

// Site is one fused multiply-add instruction in compiled code.
type Site struct {
	Target   string `json:"target"`
	Build    string `json:"build"`
	Package  string `json:"package"`
	Symbol   string `json:"symbol"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Mnemonic string `json:"mnemonic"`
	Operands string `json:"operands"`
}

// rules lists every rule a finding can have, in the report's order.
func rules() []string {
	return []string{
		cardinalvet.RuleFMA, cardinalvet.RuleAssembly, cardinalvet.RuleMathCall, cardinalvet.RuleFloatConv,
		cardinalvet.RuleMapRange, cardinalvet.RuleNondet, cardinalvet.RuleSysState, cardinalvet.RuleDirective,
	}
}

func newReport(result *cardinalvet.Result) Report {
	relative := func(name string) string {
		if rel, err := filepath.Rel(result.Dir, name); err == nil && !strings.HasPrefix(rel, "..") {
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
		Targets:  append([]string{}, result.Targets...),
		Counts:   make(map[string]int, len(rules())),
		Total:    len(result.Findings),
		Findings: make([]Finding, 0, len(result.Findings)),
	}

	for _, rule := range rules() {
		report.Counts[rule] = result.Count(rule)
	}

	for _, f := range result.Findings {
		finding := Finding{
			Rule: f.Rule, File: relative(f.Pos.Filename), Line: f.Pos.Line, Column: f.Pos.Column,
			Message: f.Message, Suggestion: f.Suggestion,
		}

		for _, site := range f.Sites {
			finding.Sites = append(finding.Sites, Site{
				Target: site.Target, Build: site.Build, Package: site.Package, Symbol: site.Symbol,
				File: relative(site.File), Line: site.Line, Mnemonic: site.Mnemonic, Operands: site.Operands,
			})
		}

		report.Findings = append(report.Findings, finding)
	}

	return report
}

func writeJSON(w io.Writer, result *cardinalvet.Result) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")

	if err := enc.Encode(newReport(result)); err != nil {
		return eris.Wrap(err, "encode the result")
	}

	return nil
}
