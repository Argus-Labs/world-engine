package vet_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/world/vet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gamePackage is the fixture of the driver tests: one violation of each rule the driver can find
// in a module, next to code that is clean or allowed. See its package comment.
const (
	gamePackage    = "./testdata/driver/game"
	gameImportPath = "github.com/argus-labs/world-engine/world/vet/testdata/driver/game"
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

	res, err := vet.Run(t.Context(), vet.Options{}, gamePackage)
	require.NoError(t, err)

	assert.Equal(t, []string{
		asmAMD64,
		asmARM64,
		"maprange game.go:37",
		"nondet game.go:42",
	}, rulePositions(res))

	assert.Equal(t, []string{gameImportPath}, res.Packages)
	assert.Equal(t, []string{
		vet.RuleAssembly, vet.RuleMapRange, vet.RuleNondet, vet.RuleSysState, vet.RuleDirective,
	}, res.Checks)

	for _, f := range res.Findings {
		assert.NotEmpty(t, f.Message, "%s has no message", f.Rule)
		assert.NotEmpty(t, f.Suggestion, "%s has no suggested fix", f.Rule)
		assert.True(t, filepath.IsAbs(f.Pos.Filename), "%s: %s is not absolute", f.Rule, f.Pos.Filename)
	}

	// Report mode: findings do not fail the run.
	assert.False(t, res.Enforce)
	require.NoError(t, res.Err())
	assert.Zero(t, res.ExitCode())
	assert.Zero(t, res.Count(vet.RuleSysState))
}

func TestRunEnforce(t *testing.T) {
	t.Parallel()

	res, err := vet.Run(t.Context(), vet.Options{Enforce: true}, gamePackage)
	require.NoError(t, err, "findings are not an error of Run")

	assert.Len(t, res.Checks, 5)
	assert.Len(t, res.Findings, 4)

	require.ErrorIs(t, res.Err(), vet.ErrFindings)
	assert.Equal(t, 1, res.ExitCode())

	// A clean package passes in enforce mode.
	clean, err := vet.Run(t.Context(), vet.Options{Enforce: true}, "../fixed")
	require.NoError(t, err)
	assert.Empty(t, clean.Findings)
	require.NoError(t, clean.Err())
	assert.Zero(t, clean.ExitCode())
}

func TestRunRejectsBadInput(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	_, err := vet.Run(ctx, vet.Options{})
	require.ErrorContains(t, err, "no package patterns")

	_, err = vet.Run(ctx, vet.Options{}, "./testdata/no-such-package")
	require.Error(t, err)

	// A package that does not type-check cannot be vouched for.
	_, err = vet.Run(ctx, vet.Options{}, "./testdata/driver/broken")
	require.ErrorContains(t, err, "do not compile")
}

func TestWriteReport(t *testing.T) {
	t.Parallel()

	res, err := vet.Run(t.Context(), vet.Options{}, gamePackage)
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, res.WriteReport(&out))

	report := out.String()

	for _, want := range []string{
		"world vet: 1 package, report mode\n  " + gameImportPath +
			"\nchecks: assembly, maprange, nondet, sysstate, directive" +
			"\nsource builds: linux/arm64, linux/amd64\n",
		// Positions are relative to the run directory, and the source line is quoted.
		"\nmaprange: 1\n  testdata/driver/game/game.go:37:2: ",
		"      | for name := range s.Scores {\n",
		"\nnondet: 1\n  testdata/driver/game/game.go:42:19: time.Since reads the wall clock\n",
		// A fix every finding of a rule shares is printed once.
		"\nassembly: 2\n  fix: write it in Go, or keep it out of the packages the simulation is built from\n" +
			"  testdata/driver/game/sum_amd64.s: hand-written assembly",
		"  testdata/driver/game/sum_arm64.s: hand-written assembly",
		"  maprange      1\n",
		"  sysstate      0\n",
		"  total         4\n",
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

	ctx := t.Context()

	run := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer

		code := vet.Main(ctx, args, &stdout, &stderr)

		return code, stdout.String(), stderr.String()
	}

	// Report mode is the default: findings, exit status 0.
	code, stdout, stderr := run(gamePackage)
	assert.Zero(t, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "world vet: 1 package, report mode\n  "+gameImportPath+
		"\nchecks: assembly, maprange, nondet, sysstate, directive"+
		"\nsource builds: linux/arm64, linux/amd64")
	assert.Contains(t, stdout, "  total         4\n")

	// Enforce mode turns the same findings into exit status 1, and still prints them.
	code, stdout, stderr = run("-enforce", gamePackage)
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "world vet: 1 package, enforce mode\n")
	assert.Contains(t, stdout, "enforce mode: findings fail the run\n")

	// Enforce mode on clean code is status 0.
	code, stdout, _ = run("-enforce", "-C", "..", "./fixed")
	assert.Zero(t, code)
	assert.Contains(t, stdout, "world vet: 1 package, enforce mode\n")
	assert.Contains(t, stdout, "no findings\na clean run is not proof of replay")

	// A run that cannot be made is status 2, with the reason on stderr.
	code, stdout, stderr = run()
	assert.Equal(t, 2, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "usage: world-vet [flags] packages...")
	assert.Contains(t, stderr, "A clean run is not proof of replay")

	code, _, stderr = run("-no-such-flag", gamePackage)
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "no-such-flag")

	code, stdout, stderr = run("./testdata/driver/broken")
	assert.Equal(t, 2, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "do not compile")
}

// TestRunChecksEveryBuild: the source analyzers check a package's files as every target builds
// them, so a file one architecture builds is checked wherever vet runs, and a package with files
// for one architecture only is checked in that build.
func TestRunChecksEveryBuild(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	res, err := vet.Run(ctx, vet.Options{Enforce: true}, "./testdata/driver/platform")
	require.NoError(t, err)
	assert.Equal(t, []string{"nondet clock_arm64.go:7"}, rulePositions(res))
	assert.Subset(t, res.Builds, []string{"linux/arm64", "linux/amd64"})
	assert.Len(t, res.Packages, 1)

	armOnly, err := vet.Run(ctx, vet.Options{}, "./testdata/driver/armonly", "./testdata/driver/platform")
	require.NoError(t, err)
	assert.Equal(t, []string{"nondet armonly_arm64.go:8", "nondet clock_arm64.go:7"}, rulePositions(armOnly))
	assert.Len(t, armOnly.Packages, 2)

	// A package no checked build includes a file of cannot be vouched for.
	_, err = vet.Run(ctx, vet.Options{}, "./testdata/driver/nowhere")
	require.ErrorContains(t, err, "no checked build (linux/arm64, linux/amd64")

	// The environment's own build joins when no target has its GOOS and GOARCH: it is the one that
	// keeps cgo on.
	other, err := vet.Run(ctx, vet.Options{
		Targets: []vet.Target{{Name: "plan9", GOOS: "plan9", GOARCH: "386"}},
	}, "./testdata/driver/platform")
	require.NoError(t, err)
	require.Len(t, other.Builds, 2)
	assert.Equal(t, "plan9/386", other.Builds[0])
}

func writeTestModule(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	goMod := []byte("module example.com/cgotest\n\ngo 1.24\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), goMod, 0o600))

	for name, src := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600))
	}

	return dir
}

func TestRunReportsCgo(t *testing.T) {
	t.Parallel()

	t.Run("quoted import C and world:allow suppression", func(t *testing.T) {
		t.Parallel()

		dir := writeTestModule(t, map[string]string{
			"plain.go": "package cgopkg\n\nfunc Plain() int { return 1 }\n",
			"cgo.go": "package cgopkg\n\n" +
				"/*\nint answer(void) { return 42; }\n*/\n" +
				"import \"C\"\n\n" +
				"func Answer() int { return int(C.answer()) }\n",
			"allowed.go": "//world:allow nondet host bridge outside simulation\n" +
				"package cgopkg\n\n" +
				"/*\nint allowed(void) { return 7; }\n*/\n" +
				"import \"C\"\n\n" +
				"func Allowed() int { return int(C.allowed()) }\n",
		})

		res, err := vet.Run(t.Context(), vet.Options{Dir: dir, Enforce: true}, ".")
		require.NoError(t, err)
		require.ErrorIs(t, res.Err(), vet.ErrFindings)
		assert.Equal(t, 1, res.ExitCode())
		assert.Equal(t, []string{"nondet cgo.go:6"}, rulePositions(res))
		assert.Contains(t, res.Findings[0].Message, "cgo runs C code")
		assert.Contains(t, res.Findings[0].Suggestion, "C code")

		var report bytes.Buffer
		require.NoError(t, res.WriteReport(&report))
		assert.Contains(t, report.String(), `cgo.go:6:8: cgo runs C code`)
		assert.Contains(t, report.String(), `| import "C"`)
	})

	t.Run("cgo-only package also checks Go body without synthetic cache findings", func(t *testing.T) {
		t.Parallel()

		out, err := exec.CommandContext(t.Context(), "go", "env", "CGO_ENABLED").Output()
		require.NoError(t, err)

		if strings.TrimSpace(string(out)) != "1" {
			t.Skip("CGO_ENABLED is not 1")
		}

		dir := writeTestModule(t, map[string]string{
			"cgo.go": "package cgoonly\n\n" +
				"/*\nint answer(void) { return 42; }\n*/\n" +
				"import \"C\"\n" +
				"import \"time\"\n\n" +
				"func Answer() int {\n" +
				"\t_ = time.Now()\n" +
				"\treturn int(C.answer())\n" +
				"}\n",
		})

		res, err := vet.Run(t.Context(), vet.Options{Dir: dir, Enforce: true}, ".")
		require.NoError(t, err)
		require.ErrorIs(t, res.Err(), vet.ErrFindings)
		assert.Equal(t, []string{"nondet cgo.go:6", "nondet cgo.go:10"}, rulePositions(res))
	})

	t.Run("raw string import C", func(t *testing.T) {
		t.Parallel()

		dir := writeTestModule(t, map[string]string{
			"plain.go": "package rawcgo\n\nfunc Plain() int { return 1 }\n",
			"raw.go": "//go:build plan9\n\n" +
				"package rawcgo\n\n" +
				"import `C`\n\n" +
				"func Raw() int { return 0 }\n",
		})

		res, err := vet.Run(t.Context(), vet.Options{
			Dir:     dir,
			Enforce: true,
			Targets: []vet.Target{{Name: "plan9", GOOS: "plan9", GOARCH: "386"}},
		}, ".")
		require.NoError(t, err)
		require.ErrorIs(t, res.Err(), vet.ErrFindings)
		assert.Equal(t, []string{"nondet raw.go:5"}, rulePositions(res))
		assert.Contains(t, res.Findings[0].Message, "cgo runs C code")
	})

	t.Run("cross-target cgo-only file beside pure Go target", func(t *testing.T) {
		t.Parallel()

		// Target-split package: pure Go on amd64, cgo-only on arm64 (excluded on cross-build).
		archDir := writeTestModule(t, map[string]string{
			"plain_amd64.go": "package splitcgo\n\nfunc Value() int { return 1 }\n",
			"cgo_arm64.go": "package splitcgo\n\n" +
				"/*\nint value(void) { return 2; }\n*/\n" +
				"import \"C\"\n\n" +
				"func Value() int { return int(C.value()) }\n",
		})

		res, err := vet.Run(t.Context(), vet.Options{Dir: archDir, Enforce: true}, ".")
		require.NoError(t, err)
		require.ErrorIs(t, res.Err(), vet.ErrFindings)
		assert.Equal(t, 1, res.ExitCode())
		assert.Equal(t, []string{"nondet cgo_arm64.go:6"}, rulePositions(res))
		assert.Contains(t, res.Findings[0].Message, "cgo runs C code")

		// Always cross-compiled target (plan9/386) so the excluded-package cgo path is exercised
		// regardless of host GOOS/GOARCH.
		plan9Dir := writeTestModule(t, map[string]string{
			"plain.go": "//go:build !plan9\n\npackage splitcgo\n\nfunc Value() int { return 1 }\n",
			"cgo_plan9.go": "//go:build plan9\n\npackage splitcgo\n\n" +
				"import \"C\"\n\n" +
				"func Value() int { return 2 }\n",
		})

		plan9Res, err := vet.Run(t.Context(), vet.Options{
			Dir:     plan9Dir,
			Enforce: true,
			Targets: []vet.Target{{Name: "plan9", GOOS: "plan9", GOARCH: "386"}},
		}, ".")
		require.NoError(t, err)
		require.ErrorIs(t, plan9Res.Err(), vet.ErrFindings)
		assert.Equal(t, []string{"nondet cgo_plan9.go:5"}, rulePositions(plan9Res))
		assert.Contains(t, plan9Res.Findings[0].Message, "cgo runs C code")
	})

	t.Run("spoofed cgo generated header in normal source file is still analyzed", func(t *testing.T) {
		t.Parallel()

		dir := writeTestModule(t, map[string]string{
			"spoof.go": "// Code generated by cmd/cgo; DO NOT EDIT.\n\n" +
				"package spoof\n\n" +
				"import \"time\"\n\n" +
				"func Bad(m map[string]int) int {\n" +
				"\t_ = time.Now()\n" +
				"\tsum := 0\n" +
				"\tfor _, v := range m {\n" +
				"\t\tsum += v\n" +
				"\t}\n" +
				"\treturn sum\n" +
				"}\n",
		})

		res, err := vet.Run(t.Context(), vet.Options{Dir: dir, Enforce: true}, ".")
		require.NoError(t, err)
		require.ErrorIs(t, res.Err(), vet.ErrFindings)
		assert.Equal(t, 1, res.ExitCode())
		assert.Equal(t, []string{"maprange spoof.go:10", "nondet spoof.go:8"}, rulePositions(res))
	})
}
