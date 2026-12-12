package vet_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The cross-architecture gate for framework code (binding decision 3 of the plan): every package
// a simulation is built from must compile to no fused multiply-add on arm64 and on amd64 at
// GOAMD64=v3, and must break no source rule, with the allowances below. A failure here is a
// determinism bug in the framework, not a style finding; a finding known to be harmless takes a
// //cardinal:allow comment with its reason. Game code is not gated; it gets a report from
// [vet.Run].

// gatedPackage is a package in the scope of the gate.
type gatedPackage struct {
	dir string // relative to this directory
	// reportOnly lists the rules whose findings in the package are logged instead of failing the
	// gate, for the reason given where the package is listed.
	reportOnly []string
}

// frameworkScope is the scope of the gate: the core and every framework package a simulation is
// built from. It is the one place to extend the gate. A framework package that runs inside a tick
// goes here when it lands, and the scan and the source rules both cover it from then on.
func frameworkScope() []gatedPackage {
	return []gatedPackage{
		// The core may range over a map where the order cannot matter, such as pooling lists it has
		// zeroed: maprange flags the loop and cannot judge it, so on the core it only reports. Every
		// other rule, float conversion included, is a hard gate.
		{dir: "..", reportOnly: []string{vet.RuleMapRange}},
		{dir: "../fixed"},
		{dir: "../detmath"},
		{dir: "../wire"},
		{dir: "../physics2d"},
		// isc is a hard gate on every rule. Its link publishes, reads and acknowledges on goroutines
		// of its own, outside the tick, and hands the tick what arrived through Admit, whose inputs
		// the journal records: nondet flags those goroutines, channels, selects and timers and
		// cannot judge them, so the three files that hold them (link.go, receiver.go, sender.go)
		// allow nondet above their package clause, with the reason. The rest of isc, which runs
		// inside the tick, has no allowance.
		{dir: "../isc"},
	}
}

// outOfScope names the framework's packages the gate does not check, and why. Every directory of
// the framework is in frameworkScope or here, so that a package added later is a choice.
func outOfScope() map[string]string {
	return map[string]string{
		"../cardinaltest": "test helpers: a game's tests import them, its simulation does not",
		"../host":         "runs the process around the shard, outside ticks",
		"../journal":      "records ticks and replays them; it calls the shard and runs outside ticks",
		"../replica":      "a client's mirror of the state: it applies what the shard sent",
		"../transport":    "carries sessions and frames, outside ticks",
		"../vet":          "this tool",
		"../testdata":     "fixtures",
	}
}

// TestFrameworkScopeIsComplete: every directory of the framework is either in the gate's scope or
// named as outside it, never both.
func TestFrameworkScopeIsComplete(t *testing.T) {
	t.Parallel()

	entries, err := os.ReadDir("..")
	require.NoError(t, err)

	gated, excluded := frameworkPackages(), outOfScope()

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		dir := "../" + entry.Name()
		_, out := excluded[dir]
		assert.NotEqual(t, slices.Contains(gated, dir), out,
			"%s: put the package in frameworkScope if a simulation runs it, or in outOfScope with the reason", dir)
	}

	for dir := range excluded {
		assert.DirExists(t, dir, "outOfScope names a package that is gone")
	}
}

// frameworkPackages lists the directories of the scope.
func frameworkPackages() []string {
	scope := frameworkScope()
	dirs := make([]string, 0, len(scope))

	for _, pkg := range scope {
		dirs = append(dirs, pkg.dir)
	}

	return dirs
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
	t.Logf("scope: %s", strings.Join(packages, " "))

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

// TestFrameworkSourceRules is the hard gate on the source of the framework packages: every rule on
// every package of the scope, but for the allowance a package lists. The log shows each package's
// report, so the scope checked is on record.
func TestFrameworkSourceRules(t *testing.T) {
	t.Parallel()

	for _, pkg := range frameworkScope() {
		res, err := vet.Run(context.Background(), vet.Options{SkipScan: true, Enforce: true}, pkg.dir)
		require.NoError(t, err)
		require.Len(t, res.Packages, 1)

		var report bytes.Buffer
		require.NoError(t, res.WriteReport(&report))
		t.Logf("%s (logged only: %v)\n%s", pkg.dir, pkg.reportOnly, report.String())

		for _, f := range res.Findings {
			if !slices.Contains(pkg.reportOnly, f.Rule) {
				assert.Fail(t, "framework code breaks a determinism rule", "%s: %s: %s", f.Pos, f.Rule, f.Message)
			}
		}
	}
}
