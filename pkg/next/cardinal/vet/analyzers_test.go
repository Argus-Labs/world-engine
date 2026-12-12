package vet_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

// Each analyzer has a fixture package under testdata/src, with a "// want" comment on every line
// that must be reported and none on the lines that must not.

func analyzer(t *testing.T, rule string) *analysis.Analyzer {
	t.Helper()

	for _, a := range vet.Analyzers() {
		if a.Name == rule {
			return a
		}
	}

	require.FailNow(t, "no analyzer for rule "+rule)

	return nil
}

// suggestions returns the suggested fix of every diagnostic, keyed by message.
func suggestions(results []*analysistest.Result) map[string]string {
	fixes := map[string]string{}

	for _, res := range results {
		for _, d := range res.Diagnostics {
			fix := ""
			if len(d.SuggestedFixes) > 0 {
				fix = d.SuggestedFixes[0].Message
			}

			fixes[d.Message] = fix
		}
	}

	return fixes
}

func TestMathCallAnalyzer(t *testing.T) {
	t.Parallel()

	fixes := suggestions(analysistest.Run(t, analysistest.TestData(), analyzer(t, vet.RuleMathCall), "mathcall"))

	const suffix = " is not bit-identical across architectures"

	assert.Equal(t, "use detmath.Hypot", fixes["math.Hypot"+suffix])
	assert.Equal(t, "use detmath.Exp", fixes["math.Exp"+suffix])
	assert.Equal(t, "use detmath.Log", fixes["math.Log"+suffix])
	assert.Equal(t, "use detmath.Sin", fixes["math.Sin"+suffix])
	assert.Equal(t, "use detmath.Cos", fixes["math.Cos"+suffix])
	assert.Equal(t, "use detmath.Tan", fixes["math.Tan"+suffix])
	assert.Equal(t, "use detmath.Atan2", fixes["math.Atan2"+suffix])
	assert.Contains(t, fixes["math.Pow"+suffix], "detmath.PowInt")
	assert.Contains(t, fixes["math.FMA"+suffix], "float64(x*y) + z")
	assert.Empty(t, fixes["math.Cbrt"+suffix], "no replacement exists, so none is suggested")
}

func TestFloatConvAnalyzer(t *testing.T) {
	t.Parallel()

	fixes := suggestions(analysistest.Run(t, analysistest.TestData(), analyzer(t, vet.RuleFloatConv), "floatconv"))

	const suffix = " differs between architectures for NaN and out-of-range values"

	assert.Equal(t, "use detmath.ToInt64(x)", fixes["conversion from float64 to int64"+suffix])
	assert.Equal(t, "use int(detmath.ToInt64(x))", fixes["conversion from float64 to int"+suffix])
	assert.Equal(t, "use detmath.ToUint32(x)", fixes["conversion from float32 to uint32"+suffix])
	assert.Equal(t, "use detmath.ToInt32(x)", fixes["conversion from floatconv.Meters to int32"+suffix])
	assert.Contains(t, fixes["conversion from float64 to uint8"+suffix], "detmath.ToUint32")
	assert.Contains(t, fixes["conversion from F to I"+suffix], "detmath.ToInt64")
}

func TestMapRangeAnalyzer(t *testing.T) {
	t.Parallel()

	fixes := suggestions(analysistest.Run(t, analysistest.TestData(), analyzer(t, vet.RuleMapRange), "maprange"))

	assert.Contains(t, fixes["range over a map visits keys in a different order on every run"],
		"slices.Sorted(maps.Keys(m))")
}

func TestNondetAnalyzer(t *testing.T) {
	t.Parallel()

	fixes := suggestions(analysistest.Run(t, analysistest.TestData(), analyzer(t, vet.RuleNondet), "nondet"))

	assert.Contains(t, fixes["time.Now reads the wall clock"], "Tick")
	assert.Contains(t, fixes["rand.Intn draws from the global random source"], "cardinal.RNG")
	assert.Contains(t, fixes["go statement: goroutines run in an order the scheduler picks"], "Signal")
	assert.Contains(t, fixes["os.Getenv does I/O or reads the environment"], "host side")
	assert.Contains(t, fixes["maphash.MakeSeed makes a seed that is random in every process"], "hash/fnv")
}

func TestSysStateAnalyzer(t *testing.T) {
	t.Parallel()

	analysistest.Run(t, analysistest.TestData(), analyzer(t, vet.RuleSysState), "sysstate")
}

// TestSysStateKnowsTheFrameworkByPath runs the rule over a game package named like the framework,
// the review's first probe: its own types are configuration, and its own Tick does not make a
// system.
func TestSysStateKnowsTheFrameworkByPath(t *testing.T) {
	t.Parallel()

	analysistest.Run(t, analysistest.TestData(), analyzer(t, vet.RuleSysState), "samename")
}

// TestNondetFindsRandomSeeds runs the rule over the review's second probe, a system that hashes
// with a new maphash seed.
func TestNondetFindsRandomSeeds(t *testing.T) {
	t.Parallel()

	analysistest.Run(t, analysistest.TestData(), analyzer(t, vet.RuleNondet), "seeded")
}

// TestAnalyzersPassTheProbeControl runs every analyzer over the two probes written within the
// rules: none reports anything.
func TestAnalyzersPassTheProbeControl(t *testing.T) {
	t.Parallel()

	for _, a := range vet.Analyzers() {
		analysistest.Run(t, analysistest.TestData(), a, "control")
	}
}

func TestDirectiveAnalyzer(t *testing.T) {
	t.Parallel()

	analysistest.Run(t, analysistest.TestData(), analyzer(t, vet.RuleDirective), "directive")
}

// TestAnalyzersAreNamedAfterTheirRules keeps the three places a rule name appears in step: the
// analyzer, the //cardinal:allow comment and the finding.
func TestAnalyzersAreNamedAfterTheirRules(t *testing.T) {
	t.Parallel()

	analyzers := vet.Analyzers()
	require.NoError(t, analysis.Validate(analyzers))

	names := make([]string, 0, len(analyzers))
	for _, a := range analyzers {
		names = append(names, a.Name)

		assert.NotEmpty(t, a.Doc)
	}

	assert.Equal(t, []string{
		vet.RuleMathCall, vet.RuleFloatConv, vet.RuleMapRange, vet.RuleNondet, vet.RuleSysState, vet.RuleDirective,
	}, names)
}
