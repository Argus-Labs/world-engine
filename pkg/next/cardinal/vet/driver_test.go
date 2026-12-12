package vet_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gamePackage is the fixture of the driver tests: one violation of each rule the driver can find
// in a module, next to code that is clean or allowed. See its package comment.
const (
	gamePackage    = "./testdata/driver/game"
	gameImportPath = "github.com/argus-labs/world-engine/pkg/next/cardinal/vet/testdata/driver/game"
)

// rulePositions renders the findings of a result as "rule file:line", the part of a finding the
// tests pin.
func rulePositions(res *vet.Result) []string {
	out := make([]string, 0, len(res.Findings))

	for _, f := range res.Findings {
		at := filepath.Base(f.Pos.Filename)
		if f.Pos.Line > 0 {
			at += ":" + strconv.Itoa(f.Pos.Line)
		}

		out = append(out, f.Rule+" "+at)
	}

	return out
}

// The fixture's assembly files: the source check loads the package for every target, so each one
// is reported, whatever the architecture the test runs on.
const (
	asmAMD64 = "assembly sum_amd64.s"
	asmARM64 = "assembly sum_arm64.s"
)

func TestRunReportsEveryRule(t *testing.T) {
	t.Parallel()

	res, err := vet.Run(context.Background(), vet.Options{}, gamePackage)
	require.NoError(t, err)

	assert.Equal(t, []string{
		"fma game.go:27",
		"fma game.go:65",
		asmAMD64,
		asmARM64,
		"mathcall game.go:30",
		"floatconv game.go:33",
		"maprange game.go:37",
		"nondet game.go:42",
	}, rulePositions(res))

	assert.Equal(t, []string{gameImportPath}, res.Packages)
	assert.Equal(t, []string{"arm64", "amd64/v3"}, res.Targets)
	assert.Equal(t, []string{
		vet.RuleFMA, vet.RuleAssembly, vet.RuleMathCall, vet.RuleFloatConv,
		vet.RuleMapRange, vet.RuleNondet, vet.RuleSysState, vet.RuleDirective,
	}, res.Checks)

	for _, f := range res.Findings {
		assert.NotEmpty(t, f.Message, "%s has no message", f.Rule)
		assert.NotEmpty(t, f.Suggestion, "%s has no suggested fix", f.Rule)
		assert.True(t, filepath.IsAbs(f.Pos.Filename), "%s: %s is not absolute", f.Rule, f.Pos.Filename)
	}

	// The fused line carries the instructions behind it. The compiler fuses this one on arm64
	// only: on amd64 it emits a plain MULSD, and an ADDSD that reads s.Position from memory.
	fma := res.Findings[0]
	require.Len(t, fma.Sites, 1)
	assert.Equal(t, "arm64", fma.Sites[0].Target)
	assert.Equal(t, "FMADDD", fma.Sites[0].Mnemonic)
	assert.Equal(t, vet.BuildPackage, fma.Sites[0].Build)
	assert.True(t, strings.HasSuffix(fma.Sites[0].Symbol, "game.Step"), fma.Sites[0].Symbol)
	assert.Contains(t, fma.Message, "arm64 1x FMADDD; amd64/v3 none")
	assert.Zero(t, fma.Pos.Column, "the compiler attributes instructions to lines, not columns")

	// A product passed to an inlined function fuses in the caller, on the callee's line.
	inlined := res.Findings[1]
	require.Len(t, inlined.Sites, 1)
	assert.Equal(t, "FNMSUBD", inlined.Sites[0].Mnemonic)
	assert.True(t, strings.HasSuffix(inlined.Sites[0].Symbol, "game.Cell"), inlined.Sites[0].Symbol)

	assert.Contains(t, res.Findings[4].Message, "math.Pow")
	assert.Contains(t, res.Findings[4].Suggestion, "detmath.PowInt")
	assert.Contains(t, res.Findings[5].Suggestion, "detmath.ToInt64")

	// Report mode: findings do not fail the run.
	assert.False(t, res.Enforce)
	require.NoError(t, res.Err())
	assert.Zero(t, res.ExitCode())
	assert.Equal(t, 2, res.Count(vet.RuleFMA))
	assert.Zero(t, res.Count(vet.RuleSysState))
}

func TestRunEnforce(t *testing.T) {
	t.Parallel()

	res, err := vet.Run(context.Background(), vet.Options{Enforce: true, SkipScan: true}, gamePackage)
	require.NoError(t, err, "findings are not an error of Run")

	// Without the scan there is no fma finding and no target.
	assert.Empty(t, res.Targets)
	assert.NotContains(t, res.Checks, vet.RuleFMA)
	assert.Len(t, res.Checks, 7)
	assert.Zero(t, res.Count(vet.RuleFMA))
	assert.Len(t, res.Findings, 6)

	require.ErrorIs(t, res.Err(), vet.ErrFindings)
	assert.Equal(t, 1, res.ExitCode())

	// A clean package passes in enforce mode.
	clean, err := vet.Run(context.Background(), vet.Options{Enforce: true}, "../fixed")
	require.NoError(t, err)
	assert.Empty(t, clean.Findings)
	require.NoError(t, clean.Err())
	assert.Zero(t, clean.ExitCode())
}

// TestRunScansTestBinaries shows the scan reaching test files when asked to. The source analyzers
// never do: the test file of the fixture reads the clock and calls [math.Sin].
func TestRunScansTestBinaries(t *testing.T) {
	t.Parallel()

	res, err := vet.Run(context.Background(), vet.Options{Tests: true}, gamePackage)
	require.NoError(t, err)

	assert.Equal(t, []string{
		"fma game.go:27",
		"fma game.go:65",
		"fma game_test.go:20",
		asmAMD64,
		asmARM64,
		"mathcall game.go:30",
		"floatconv game.go:33",
		"maprange game.go:37",
		"nondet game.go:42",
	}, rulePositions(res))

	assert.Contains(t, res.Findings[0].Message, "(also in the test binary build)")
	assert.Contains(t, res.Findings[2].Message,
		"arm64 1x FMADDD; amd64/v3 1x VFMADD231SD (in the test binary build only)")
}

// TestScanWithProfile runs the scan with a CPU profile. The profile is empty, so the builds match
// the plain ones; the test pins that both are made and reported apart.
func TestScanWithProfile(t *testing.T) {
	t.Parallel()

	profile := filepath.Join(t.TempDir(), "cpu.pprof")

	file, err := os.Create(profile)
	require.NoError(t, err)
	require.NoError(t, pprof.StartCPUProfile(file))
	pprof.StopCPUProfile()
	require.NoError(t, file.Close())

	res, err := vet.ScanFMA(context.Background(), vet.ScanOptions{PGO: profile}, "./testdata/asm/fused")
	require.NoError(t, err)

	builds := map[string]int{}
	for _, unit := range res.Units {
		builds[unit.Target+" "+unit.Build] = unit.Functions
	}

	assert.Equal(t, map[string]int{
		"arm64 package": 15, "arm64 package pgo": 15, "amd64/v3 package": 15, "amd64/v3 package pgo": 15,
	}, builds)

	plain, profiled := 0, 0

	for _, site := range res.Sites {
		if site.Build == vet.BuildPackage {
			plain++
		} else {
			profiled++
		}
	}

	assert.Equal(t, 14, plain)
	assert.Equal(t, plain, profiled)

	_, err = vet.ScanFMA(context.Background(), vet.ScanOptions{PGO: "testdata/no-such.pprof"}, "./testdata/asm/fused")
	require.ErrorContains(t, err, "PGO profile")
}

func TestRunRejectsBadInput(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	_, err := vet.Run(ctx, vet.Options{})
	require.ErrorContains(t, err, "no package patterns")

	_, err = vet.Run(ctx, vet.Options{SkipScan: true}, "./testdata/no-such-package")
	require.Error(t, err)

	// A package that does not type-check cannot be vouched for.
	_, err = vet.Run(ctx, vet.Options{SkipScan: true}, "./testdata/driver/broken")
	require.ErrorContains(t, err, "do not compile")
}

func TestWriteReport(t *testing.T) {
	t.Parallel()

	res, err := vet.Run(context.Background(), vet.Options{}, gamePackage)
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, res.WriteReport(&out))

	report := out.String()

	for _, want := range []string{
		"cardinal vet: 1 package, report mode\n  " + gameImportPath +
			"\nchecks: fma, assembly, mathcall, floatconv, maprange, nondet, sysstate, directive" +
			"\nsource builds: linux/arm64, linux/amd64/v3",
		"\nassembly scan: arm64, amd64/v3\n",
		"\nfma: 2\n",
		// Positions are relative to the run directory, and the source line is quoted.
		"  testdata/driver/game/game.go:27: fused multiply-add: arm64 1x FMADDD; amd64/v3 none\n",
		"      | s.Position = s.Position + s.Velocity*dt\n",
		"      in game.Step\n",
		// A fix every finding of a rule shares is printed once.
		"\nfma: 2\n  fix: round the product before it meets the add or subtract: float64(a*b) + c",
		"  testdata/driver/game/game.go:65: fused multiply-add: arm64 1x FNMSUBD; amd64/v3 none\n" +
			"      | return math.Floor(v - 0.5)\n      in game.Cell\n      note: the product is not on this line",
		"\nmathcall: 1\n  testdata/driver/game/game.go:30:21: math.Pow is not bit-identical across architectures\n",
		"      fix: use detmath.PowInt when the exponent is a whole number",
		"\nfloatconv: 1\n  testdata/driver/game/game.go:33:10: ",
		"\nmaprange: 1\n  testdata/driver/game/game.go:37:2: ",
		"\nnondet: 1\n  testdata/driver/game/game.go:42:19: time.Since reads the wall clock\n",
		"\nassembly: 2\n  fix: write it in Go, or keep it out of the packages the simulation is built from\n" +
			"  testdata/driver/game/sum_amd64.s: hand-written assembly",
		"  testdata/driver/game/sum_arm64.s: hand-written assembly",
		"  fma           2   source lines; 2 instructions on arm64, 0 instructions on amd64/v3\n",
		"  mathcall      1\n",
		"  sysstate      0\n",
		"  total         8\n",
		"report mode: findings do not fail the run; pass --enforce to gate on them\n" +
			"a clean run is not proof of replay: test replay on every architecture you deploy to\n",
	} {
		assert.Contains(t, report, want)
	}

	// The allowed map range and the test file are not in it.
	assert.NotContains(t, report, "game.go:56")
	assert.NotContains(t, report, "game_test.go")
}

func TestMainExitStatus(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	run := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer

		code := vet.Main(ctx, args, &stdout, &stderr)

		return code, stdout.String(), stderr.String()
	}

	// Report mode is the default: findings, exit status 0.
	code, stdout, stderr := run("-no-scan", gamePackage)
	assert.Zero(t, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "cardinal vet: 1 package, report mode\n  "+gameImportPath+
		"\nchecks: assembly, mathcall, floatconv, maprange, nondet, sysstate, directive"+
		"\nsource builds: linux/arm64, linux/amd64/v3")
	assert.Contains(t, stdout, "\nassembly scan: skipped\n")
	assert.Contains(t, stdout, "  total         6\n")

	// Enforce mode turns the same findings into exit status 1, and still prints them.
	code, stdout, stderr = run("-enforce", "-no-scan", gamePackage)
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "cardinal vet: 1 package, enforce mode\n")
	assert.Contains(t, stdout, "enforce mode: findings fail the run\n")

	// Enforce mode on clean code is status 0.
	code, stdout, _ = run("-enforce", "-no-scan", "-C", "..", "./fixed", "./detmath")
	assert.Zero(t, code)
	assert.Contains(t, stdout, "cardinal vet: 2 packages, enforce mode\n")
	assert.Contains(t, stdout, "no findings\na clean run is not proof of replay")

	// A run that cannot be made is status 2, with the reason on stderr.
	code, stdout, stderr = run()
	assert.Equal(t, 2, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "usage: cardinal-vet [flags] packages...")
	assert.Contains(t, stderr, "A clean run is not proof of replay")

	code, _, stderr = run("-no-such-flag", gamePackage)
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "no-such-flag")

	code, stdout, stderr = run("-no-scan", "./testdata/driver/broken")
	assert.Equal(t, 2, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "do not compile")
}

// TestRunChecksEveryBuild: the source analyzers check a package's files as every target builds
// them, so a file one architecture builds is checked wherever vet runs, and a package with files
// for one architecture only is checked in that build.
func TestRunChecksEveryBuild(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	res, err := vet.Run(ctx, vet.Options{Enforce: true, SkipScan: true}, "./testdata/driver/platform")
	require.NoError(t, err)
	assert.Equal(t, []string{"nondet clock_arm64.go:7"}, rulePositions(res))
	assert.Subset(t, res.Builds, []string{"linux/arm64", "linux/amd64/v3"})
	assert.Len(t, res.Packages, 1)

	armOnly, err := vet.Run(ctx, vet.Options{SkipScan: true}, "./testdata/driver/armonly", "./testdata/driver/platform")
	require.NoError(t, err)
	assert.Equal(t, []string{"nondet armonly_arm64.go:8", "nondet clock_arm64.go:7"}, rulePositions(armOnly))
	assert.Len(t, armOnly.Packages, 2)

	// A package no checked build includes a file of cannot be vouched for.
	_, err = vet.Run(ctx, vet.Options{SkipScan: true}, "./testdata/driver/nowhere")
	require.ErrorContains(t, err, "no checked build (linux/arm64, linux/amd64/v3")

	// The environment's own build joins when no target has its GOOS and GOARCH: it is the one that
	// keeps cgo on.
	other, err := vet.Run(ctx, vet.Options{
		SkipScan: true,
		Targets:  []vet.Target{{Name: "plan9", GOOS: "plan9", GOARCH: "386"}},
	}, "./testdata/driver/platform")
	require.NoError(t, err)
	require.Len(t, other.Builds, 2)
	assert.Equal(t, "plan9/386", other.Builds[0])
}
