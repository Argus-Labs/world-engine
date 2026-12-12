package vet

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
)

// ErrNoAssembly is returned when a build printed no compiled functions. An empty listing must not
// pass as "no fused multiply-add found", so the scan fails instead.
var ErrNoAssembly = errors.New("vet: the compiler printed no assembly")

// Build names, as they appear in [FMASite.Build] and [ScanUnit.Build].
const (
	BuildPackage    = "package"
	BuildTestBinary = "test binary"
	pgoSuffix       = " pgo"
)

// Target is one build configuration whose compiler fuses a multiply and an add into one
// instruction. The scan sets all three variables explicitly, so it does not depend on the
// environment it runs in.
type Target struct {
	Name    string // label used in findings: "arm64", "amd64/v3"
	GOOS    string
	GOARCH  string
	GOAMD64 string // empty for targets other than amd64
}

// FusingTargets returns the two targets the cross-architecture gate scans. Both are needed: arm64
// fuses the add and both subtract forms, amd64 at GOAMD64=v3 fuses only a*b+c, and the two pick
// different products on the same source line, so neither covers the other.
func FusingTargets() []Target {
	return []Target{
		{Name: "arm64", GOOS: "linux", GOARCH: "arm64"},
		{Name: "amd64/v3", GOOS: "linux", GOARCH: "amd64", GOAMD64: "v3"},
	}
}

func (t Target) env() []string {
	env := []string{"GOOS=" + t.GOOS, "GOARCH=" + t.GOARCH}
	if t.GOAMD64 != "" {
		env = append(env, "GOAMD64="+t.GOAMD64)
	}

	return env
}

// ScanOptions configures [ScanFMA].
type ScanOptions struct {
	// Dir is the directory the go command runs in, which is also what the patterns are relative
	// to. Empty means the current directory.
	Dir string
	// Targets defaults to [FusingTargets].
	Targets []Target
	// Tests also compiles the test binary of every matched package. Test code needs scanning when
	// it computes values a golden file is compared against.
	Tests bool
	// PGO names a CPU profile. When set, every build is repeated with -pgo: a profile changes
	// inlining, and inlining is what lets an unrounded product meet an add in another function.
	PGO string
}

// FMASite is one fused multiply-add instruction in compiled code.
type FMASite struct {
	Target   string // [Target.Name]
	Build    string // [BuildPackage] or [BuildTestBinary], with " pgo" appended for a -pgo build
	Package  string // compilation unit, as the go command prints it
	Symbol   string // enclosing function; after inlining this is the caller
	File     string // source file the instruction is attributed to
	Line     int
	Mnemonic string
	Operands string
}

// ScanUnit counts what the compiler printed for one compilation unit of one build.
type ScanUnit struct {
	Target       string
	Build        string
	Package      string
	Functions    int // function symbols
	Instructions int // instruction lines parsed inside them
}

// ScanResult is everything one [ScanFMA] call saw.
type ScanResult struct {
	Sites []FMASite
	Units []ScanUnit
}

// ScanFMA compiles the packages matching patterns for every target and returns each fused
// multiply-add instruction the compiler emitted, with the function it sits in and the source line
// it came from.
//
// The compiler is the authority here, not the source: a product fuses whenever it reaches an add
// or subtract unrounded, including through a local, a struct field, or a function that is inlined
// into its caller. Every symbol of a compilation unit counts, so generic functions from other
// packages are scanned where they are instantiated. Hand-written assembly files are not compiled
// by the Go compiler and are not scanned.
//
// It returns [ErrNoAssembly] when a build printed no functions at all.
func ScanFMA(ctx context.Context, opts ScanOptions, patterns ...string) (ScanResult, error) {
	if len(patterns) == 0 {
		return ScanResult{}, errors.New("vet: no package patterns")
	}

	targets := opts.Targets
	if len(targets) == 0 {
		targets = FusingTargets()
	}

	pgos := []string{""}

	if opts.PGO != "" {
		abs, err := filepath.Abs(opts.PGO)
		if err != nil {
			return ScanResult{}, fmt.Errorf("vet: resolving the PGO profile: %w", err)
		}

		if _, err = os.Stat(abs); err != nil {
			return ScanResult{}, fmt.Errorf("vet: reading the PGO profile: %w", err)
		}

		pgos = append(pgos, abs)
	}

	results := make([]ScanResult, len(targets))
	group, groupCtx := errgroup.WithContext(ctx)

	for i, target := range targets {
		group.Go(func() error {
			res, err := scanTarget(groupCtx, opts, target, pgos, patterns)
			results[i] = res

			return err
		})
	}

	if err := group.Wait(); err != nil {
		return ScanResult{}, err
	}

	var merged ScanResult
	for _, res := range results {
		merged.Sites = append(merged.Sites, res.Sites...)
		merged.Units = append(merged.Units, res.Units...)
	}

	return merged, nil
}

// scanTarget runs every build of one target.
func scanTarget(ctx context.Context, opts ScanOptions, target Target, pgos, patterns []string) (ScanResult, error) {
	var (
		res      ScanResult
		testPkgs []string
	)

	if opts.Tests {
		listed, err := goOutput(ctx, opts.Dir, target, append([]string{"list"}, patterns...))
		if err != nil {
			return ScanResult{}, err
		}

		testPkgs = strings.Fields(string(listed))
	}

	for _, pgo := range pgos {
		build := BuildPackage
		if pgo != "" {
			build += pgoSuffix
		}

		args := append(buildArgs([]string{"build"}, pgo), patterns...)
		if err := scanBuild(ctx, opts.Dir, target, build, args, &res); err != nil {
			return ScanResult{}, err
		}

		for _, pkg := range testPkgs {
			build = BuildTestBinary
			if pgo != "" {
				build += pgoSuffix
			}

			args = append(buildArgs([]string{"test", "-c", "-o", os.DevNull}, pgo), pkg)
			if err := scanBuild(ctx, opts.Dir, target, build, args, &res); err != nil {
				return ScanResult{}, err
			}
		}
	}

	return res, nil
}

func buildArgs(verb []string, pgo string) []string {
	args := slices.Clone(verb)
	if pgo != "" {
		args = append(args, "-pgo="+pgo)
	}

	// -S makes the compiler print the assembly of the packages named on the command line. The go
	// command caches that output and replays it on a warm build, so no -a is needed; scanBuild
	// checks that functions were printed instead of trusting an empty listing.
	//
	// -buildvcs=false keeps the scan working in a directory whose version control state the go
	// command cannot read (a fresh scaffold, a copy with no .git); the stamp is not in the listing.
	return append(args, "-buildvcs=false", "-gcflags=-S")
}

// scanBuild runs one go command and adds what its listing contains to res.
func scanBuild(ctx context.Context, dir string, target Target, build string, args []string, res *ScanResult) error {
	out, err := goOutput(ctx, dir, target, args)
	if err != nil {
		return err
	}

	sites, units := parseAsm(out)
	functions := 0

	for i := range units {
		units[i].Target, units[i].Build = target.Name, build
		functions += units[i].Functions

		// A function symbol with no parsable instruction means the listing format changed. Passing
		// then would report "clean" for code that was never read.
		if units[i].Functions > 0 && units[i].Instructions == 0 {
			return fmt.Errorf("%w: %s, %s of %s: %d functions but no instruction lines",
				ErrNoAssembly, target.Name, build, units[i].Package, units[i].Functions)
		}
	}

	// A test binary of a package without test files prints nothing, which is fine.
	if functions == 0 && !strings.HasPrefix(build, BuildTestBinary) {
		return fmt.Errorf("%w: %s, go %s", ErrNoAssembly, target.Name, strings.Join(args, " "))
	}

	for i := range sites {
		sites[i].Target, sites[i].Build = target.Name, build
	}

	res.Sites = append(res.Sites, sites...)
	res.Units = append(res.Units, units...)

	return nil
}

// goOutput runs the go command for target and returns everything it printed.
func goOutput(ctx context.Context, dir string, target Target, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), target.env()...)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("vet: go %s for %s: %w\n%s", strings.Join(args, " "), target.Name, err, tail(out))
	}

	return out, nil
}

// tail keeps the end of a failed command's output, where the go command prints the error.
func tail(out []byte) []byte {
	const keep = 4096
	if len(out) > keep {
		return out[len(out)-keep:]
	}

	return out
}

// parseAsm reads a `go build -gcflags=-S` listing. The go command prints a "# import/path" header
// before each compilation unit; inside it, a function starts at an unindented "name STEXT ..."
// line and its instructions follow as "\t0x0010 00016 (file.go:12)\tMNEMONIC\toperands".
func parseAsm(out []byte) ([]FMASite, []ScanUnit) {
	var (
		sites  []FMASite
		units  []ScanUnit
		symbol string
		inText bool
	)

	unit := func() *ScanUnit {
		if len(units) == 0 {
			units = append(units, ScanUnit{})
		}

		return &units[len(units)-1]
	}

	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 1<<16), 1<<26)

	for sc.Scan() {
		line := sc.Text()

		switch {
		case strings.HasPrefix(line, "# "):
			units = append(units, ScanUnit{Package: strings.TrimPrefix(line, "# ")})
			inText = false
		case !strings.HasPrefix(line, "\t"):
			// A symbol header. Data symbols (SRODATA and friends) end the current function.
			symbol, inText = symbolHeader(line)
			if inText {
				unit().Functions++
			}
		case inText:
			site, ok := parseInstruction(line)
			if !ok {
				continue
			}

			unit().Instructions++

			if isFMA(site.Mnemonic) {
				site.Package, site.Symbol = unit().Package, symbol
				sites = append(sites, site)
			}
		}
	}

	return sites, units
}

// symbolHeader returns the name of the function a "name STEXT ..." line starts.
func symbolHeader(line string) (string, bool) {
	name, _, ok := strings.Cut(line, " STEXT")
	if !ok {
		return "", false
	}

	return name, true
}

// parseInstruction splits one instruction line. Hex dump lines share the leading "\t0x" but have
// no source position, so they do not parse.
func parseInstruction(line string) (FMASite, bool) {
	fields := strings.SplitN(line, "\t", 4)
	if len(fields) < 3 || fields[0] != "" {
		return FMASite{}, false
	}

	open := strings.IndexByte(fields[1], '(')
	if !strings.HasPrefix(fields[1], "0x") || open < 0 || !strings.HasSuffix(fields[1], ")") {
		return FMASite{}, false
	}

	file, lineText, ok := strings.CutLast(fields[1][open+1:len(fields[1])-1], ":")
	if !ok {
		return FMASite{}, false
	}

	lineNo, err := strconv.Atoi(lineText)
	if err != nil {
		return FMASite{}, false
	}

	site := FMASite{File: file, Line: lineNo, Mnemonic: fields[2]}
	if len(fields) == 4 {
		site.Operands = fields[3]
	}

	return site, true
}

// isFMA reports whether mnemonic is a fused multiply-add as the Go assembler spells it.
//
// arm64 has FMADD, FMSUB, FNMADD and FNMSUB with a D or S suffix. amd64 has the VFMADD, VFMSUB,
// VFNMADD and VFNMSUB families (132, 213 and 231 operand orders; SD, SS, PD and PS forms), plus
// the alternating VFMADDSUB and VFMSUBADD.
func isFMA(mnemonic string) bool {
	switch mnemonic {
	case "FMADDD", "FMADDS", "FMSUBD", "FMSUBS", "FNMADDD", "FNMADDS", "FNMSUBD", "FNMSUBS":
		return true
	}

	for _, prefix := range []string{"VFMADD", "VFMSUB", "VFNMADD", "VFNMSUB"} {
		if strings.HasPrefix(mnemonic, prefix) {
			return true
		}
	}

	return false
}
