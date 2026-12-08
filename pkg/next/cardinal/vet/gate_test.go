package vet_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The cross-architecture gate for framework code (binding decision 3 of the plan): the packages
// below must compile to no fused multiply-add on arm64 and on amd64 at GOAMD64=v3, and must call
// no math function outside the exact set. A failure here is a determinism bug in the framework,
// not a style finding. Game code is not gated; it gets a report from [vet.Run].

// corePackage is the framework core, relative to this directory. The cross-architecture rules are
// a hard gate on it. The other rules are logged as a report: they are written for simulation code,
// and the core is the machinery that makes simulation code deterministic. It ranges over maps
// where the order cannot matter (a set intersection, a deep copy) and runs the systems of a wave
// on goroutines it joins, which the rules flag but cannot judge.
const corePackage = ".."

// strictPackages are the framework packages every rule is a hard gate on. Add a framework package
// with float code here when it lands (physics2d is next), or next to corePackage if it needs the
// same allowance.
func strictPackages() []string {
	return []string{"../fixed", "../detmath", "../physics2d"}
}

// frameworkPackages lists every gated package.
func frameworkPackages() []string {
	return append([]string{corePackage}, strictPackages()...)
}

// crossArchRules are the source rules that are a hard gate on every framework package. The fused
// multiply-add scan is the other half of the gate; hand-written assembly is in the list because
// the scan cannot see into it, and a malformed escape hatch because it would otherwise hide one of
// the others.
func crossArchRules() []string {
	return []string{vet.RuleMathCall, vet.RuleAssembly, vet.RuleDirective}
}

// probePackage is the consumer probe: see its package comment.
const probePackage = "./testdata/asm/probe"

func describeSites(sites []vet.FMASite) string {
	var b strings.Builder

	for _, s := range sites {
		fmt.Fprintf(&b, "\n  %s %s: %s:%d: ", s.Target, s.Build, s.File, s.Line)
		fmt.Fprintf(&b, "%s %s in %s", s.Mnemonic, s.Operands, s.Symbol)
	}

	return b.String()
}

// TestFrameworkHasNoFusedMultiplyAdd is the hard gate on the compiled framework packages.
func TestFrameworkHasNoFusedMultiplyAdd(t *testing.T) {
	t.Parallel()

	packages := frameworkPackages()

	res, err := vet.ScanFMA(context.Background(), vet.ScanOptions{}, packages...)
	require.NoError(t, err)

	// An empty listing must not pass: every package has to show compiled functions on both
	// targets.
	require.Len(t, res.Units, len(packages)*len(vet.FusingTargets()))

	for _, unit := range res.Units {
		assert.Positive(t, unit.Functions, "%s: no functions printed for %s", unit.Target, unit.Package)
		t.Logf("%-8s %-70s %4d functions, %6d instructions",
			unit.Target, unit.Package, unit.Functions, unit.Instructions)
	}

	require.Empty(t, res.Sites,
		"framework code compiles to %d fused multiply-add instruction(s), so its results differ between "+
			"architectures. Round the product on each reported line with float64(...):%s",
		len(res.Sites), describeSites(res.Sites))
}

// TestFrameworkFloatAPIDoesNotFuseInCallers scans the consumer probe. It fails when an exported
// function of fixed or detmath returns an unrounded product, or adds to an operand it did not
// round: either one fuses in the caller once the function is inlined there.
func TestFrameworkFloatAPIDoesNotFuseInCallers(t *testing.T) {
	t.Parallel()

	res, err := vet.ScanFMA(context.Background(), vet.ScanOptions{}, probePackage)
	require.NoError(t, err)
	require.Len(t, res.Units, len(vet.FusingTargets()))

	for _, unit := range res.Units {
		assert.Positive(t, unit.Functions, "%s: no functions printed for %s", unit.Target, unit.Package)
	}

	require.Empty(t, res.Sites,
		"a framework float function fuses once inlined into a caller: round what it returns and the "+
			"operands it receives:%s", describeSites(res.Sites))
}

// TestFrameworkSourceRules is the hard gate on the source of the framework packages: the math
// allowlist everywhere, and every rule on the packages of the determinism toolkit itself.
func TestFrameworkSourceRules(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	strict, err := vet.Run(ctx, vet.Options{SkipScan: true, Enforce: true}, strictPackages()...)
	require.NoError(t, err)
	require.Len(t, strict.Packages, len(strictPackages()))

	var report bytes.Buffer
	require.NoError(t, strict.WriteReport(&report))
	require.NoError(t, strict.Err(), "framework code breaks a determinism rule:\n%s", report.String())

	core, err := vet.Run(ctx, vet.Options{SkipScan: true}, corePackage)
	require.NoError(t, err)
	require.Len(t, core.Packages, 1)

	gated := crossArchRules()

	for _, f := range core.Findings {
		line := fmt.Sprintf("%s: %s: %s", f.Pos, f.Rule, f.Message)
		if f.Suggestion != "" {
			line += " (fix: " + f.Suggestion + ")"
		}

		if slices.Contains(gated, f.Rule) {
			assert.Fail(t, "the framework core breaks a cross-architecture rule", line)
		} else {
			t.Log("report only: " + line)
		}
	}
}
