package vet_test

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The gate for framework code: every package a simulation is built from must break no source
// rule, with the allowances below. A failure here is a determinism bug in the framework, not a
// style finding; a finding known to be harmless takes a //cardinal:allow comment with its reason.
// Game code is not gated; it gets a report from [vet.Run].

// gatedPackage is a package in the scope of the gate.
type gatedPackage struct {
	dir string // relative to this directory
	// reportOnly lists the rules whose findings in the package are logged instead of failing the
	// gate, for the reason given where the package is listed.
	reportOnly []string
}

// frameworkScope is the scope of the gate: the core and every framework package a simulation is
// built from. It is the one place to extend the gate. A framework package that runs inside a tick
// goes here when it lands, and the source rules cover it from then on.
func frameworkScope() []gatedPackage {
	return []gatedPackage{
		// The core may range over a map where the order cannot matter, such as pooling lists it has
		// zeroed: maprange flags the loop and cannot judge it, so on the core it only reports. Every
		// other rule is a hard gate.
		{dir: "..", reportOnly: []string{vet.RuleMapRange}},
		{dir: "../fixed"},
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

// TestFrameworkSourceRules is the hard gate on the source of the framework packages: every rule on
// every package of the scope, but for the allowance a package lists. The log shows each package's
// report, so the scope checked is on record.
func TestFrameworkSourceRules(t *testing.T) {
	t.Parallel()

	for _, pkg := range frameworkScope() {
		res, err := vet.Run(context.Background(), vet.Options{Enforce: true}, pkg.dir)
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
