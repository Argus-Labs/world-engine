package vet

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cardinalvet "github.com/argus-labs/world-engine/pkg/next/cardinal/vet"

	pkgerrors "github.com/argus-labs/world-engine/cli/internal/errors"
)

// The packages the tests run the command on, relative to this directory.
const (
	// seededPkg has exactly one violation of every rule.
	seededPkg  = "./testdata/seeded"
	seededFile = "testdata/seeded/seeded.go"
	// brokenPkg does not type-check.
	brokenPkg = "./testdata/broken"
	// templatePkgs is the game the `next-basic` template ships.
	templatePkgs = "../../../pkg/template/next-basic/..."
)

// seededRules are the rules the fixture breaks once each, with the comment that marks the line
// before each violation.
func seededRules() map[string]string {
	return map[string]string{
		cardinalvet.RuleMapRange:  "// maprange:",
		cardinalvet.RuleNondet:    "// nondet:",
		cardinalvet.RuleSysState:  "// sysstate:",
		cardinalvet.RuleDirective: "// directive:",
	}
}

// markedLine returns the number of the line after the one that holds marker in the fixture.
func markedLine(t *testing.T, marker string) int {
	t.Helper()

	source, err := os.ReadFile(filepath.FromSlash(seededFile))
	require.NoError(t, err)

	for i, line := range strings.Split(string(source), "\n") {
		if strings.Contains(line, marker) {
			return i + 2
		}
	}

	require.FailNow(t, "the fixture has no line marked "+marker)

	return 0
}

// vet runs the command and returns what it printed and the error it returned.
func vet(t *testing.T, cmd Cmd) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := cmd.run(context.Background(), &out)

	return out.String(), err
}

// TestVetReportsEverySeededViolation: on a package with one violation of each source rule,
// `world vet --json` reports each at its line, and nothing else: the code that is clean, and the
// two findings a //cardinal:allow comment covers, stay out.
func TestVetReportsEverySeededViolation(t *testing.T) {
	t.Parallel()

	out, err := vet(t, Cmd{Packages: []string{seededPkg}, JSON: true})
	require.NoError(t, err, "a run that only reports does not fail on findings")

	var report Report

	require.NoError(t, json.Unmarshal([]byte(out), &report), "the output is one JSON document: %s", out)

	assert.False(t, report.Enforce)
	assert.Equal(t, rules(), report.Checks, "the JSON names every check that ran")
	assert.Equal(t, []string{"linux/arm64", "linux/amd64"}, report.Builds, "and every build the source rules read")
	require.Len(t, report.Packages, 1)
	assert.True(t, strings.HasSuffix(report.Packages[0], "/cli/commands/vet/testdata/seeded"), report.Packages[0])

	want := seededRules()
	assert.Equal(t, len(want), report.Total)
	require.Len(t, report.Findings, len(want))

	for _, finding := range report.Findings {
		marker, seeded := want[finding.Rule]
		require.True(t, seeded, "an unexpected %s finding: %+v", finding.Rule, finding)

		assert.Equal(t, 1, report.Counts[finding.Rule], finding.Rule)
		assert.Equal(t, seededFile, finding.File, finding.Rule)
		assert.Equal(t, markedLine(t, marker), finding.Line, "%s: %s", finding.Rule, finding.Message)
		assert.NotEmpty(t, finding.Message, finding.Rule)

		assert.Positive(t, finding.Column, finding.Rule)

		delete(want, finding.Rule)
	}

	assert.Empty(t, want, "rules with no finding")
	assert.Zero(t, report.Counts[cardinalvet.RuleAssembly])
	assert.Len(t, report.Counts, 5, "every rule has a count, zero or not")
}

// TestVetReportFormat: without --json the output is the report cardinal-vet prints.
func TestVetReportFormat(t *testing.T) {
	t.Parallel()

	out, err := vet(t, Cmd{Packages: []string{seededPkg}})
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(out, "cardinal vet: 1 package, report mode\n"), out)
	assert.Contains(t, out, "\nmaprange: 1\n")
	assert.Contains(t, out, "\nsysstate: 1\n")
	assert.Contains(t, out, "\nsummary\n")
	assert.Contains(t, out, "  total         4\n")
	assert.Contains(t, out, "report mode: findings do not fail the run")

	// What the library prints for the same run, byte for byte.
	result, err := cardinalvet.Run(context.Background(), cardinalvet.Options{}, seededPkg)
	require.NoError(t, err)

	var want bytes.Buffer

	require.NoError(t, result.WriteReport(&want))
	assert.Equal(t, want.String(), out)
}

// TestVetExitCodes: 0 for a clean run and for one that only reports, 1 with --enforce and
// findings, 2 when the check could not be made.
func TestVetExitCodes(t *testing.T) {
	t.Parallel()

	t.Run("report mode with findings", func(t *testing.T) {
		t.Parallel()

		_, err := vet(t, Cmd{Packages: []string{seededPkg}})
		require.NoError(t, err)
		assert.Zero(t, pkgerrors.ExitCode(err))
	})

	t.Run("enforce mode with findings", func(t *testing.T) {
		t.Parallel()

		out, err := vet(t, Cmd{Packages: []string{seededPkg}, Enforce: true})
		require.ErrorIs(t, err, ErrFindings)
		assert.Equal(t, pkgerrors.ExitFailed, pkgerrors.ExitCode(err))
		assert.False(t, pkgerrors.ShouldPrint(err), "the report is the message")
		assert.Contains(t, out, "enforce mode: findings fail the run")
	})

	t.Run("enforce mode as JSON", func(t *testing.T) {
		t.Parallel()

		out, err := vet(t, Cmd{Packages: []string{seededPkg}, Enforce: true, JSON: true})
		require.ErrorIs(t, err, ErrFindings)
		assert.Equal(t, pkgerrors.ExitFailed, pkgerrors.ExitCode(err))

		var report Report

		require.NoError(t, json.Unmarshal([]byte(out), &report))
		assert.True(t, report.Enforce)
		assert.Equal(t, 4, report.Total)
		assert.Equal(t, rules(), report.Checks)
		assert.Equal(t, []string{"linux/arm64", "linux/amd64"}, report.Builds,
			"the source rules read every target's build")
	})

	t.Run("a package that does not compile", func(t *testing.T) {
		t.Parallel()

		out, err := vet(t, Cmd{Packages: []string{brokenPkg}})
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrFindings)
		assert.Equal(t, pkgerrors.ExitUsage, pkgerrors.ExitCode(err))
		assert.True(t, pkgerrors.ShouldPrint(err))
		assert.Empty(t, out, "no report of a check that was not made")
	})

	t.Run("a pattern that matches nothing", func(t *testing.T) {
		t.Parallel()

		_, err := vet(t, Cmd{Packages: []string{"./testdata/no-such-package"}, Enforce: true})
		require.Error(t, err)
		assert.Equal(t, pkgerrors.ExitUsage, pkgerrors.ExitCode(err))
	})
}

// TestVetIsCleanOnTheTemplate: the game `world create` scaffolds from the next-basic template
// passes every rule in the mode that fails on a finding.
func TestVetIsCleanOnTheTemplate(t *testing.T) {
	t.Parallel()

	out, err := vet(t, Cmd{Packages: []string{templatePkgs}, Enforce: true})
	require.NoError(t, err, out)

	assert.Contains(t, out, "cardinal vet: 2 packages, enforce mode\n")
	assert.Contains(t, out, "  total         0\nno findings\n")
}

// TestVetDefaultsToEveryPackageOfTheDirectory: with no package named the command checks ./...,
// from the directory -C names.
func TestVetDefaultsToEveryPackageOfTheDirectory(t *testing.T) {
	t.Parallel()

	out, err := vet(t, Cmd{Dir: filepath.FromSlash("../../../pkg/template/next-basic"), JSON: true})
	require.NoError(t, err)

	var report Report

	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Len(t, report.Packages, 2, "the shard's main package and its game package: %v", report.Packages)
	assert.Zero(t, report.Total)
	assert.Empty(t, report.Findings)
	assert.Contains(t, out, `"findings": []`, "an empty list, not null")
}
