package vet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

// ErrFindings is what [Result.Err] returns in enforce mode when there are findings.
var ErrFindings = errors.New("vet: determinism findings")

// RuleAssembly is a hand-written assembly file in a checked package. The Go compiler never sees
// it, so neither the scan nor an analyzer can vouch for what it computes.
const RuleAssembly = "assembly"

// reportOrder is the order rules appear in a report: compiled code first, then source.
func reportOrder() []string {
	return []string{
		RuleFMA, RuleAssembly, RuleMathCall, RuleFloatConv, RuleMapRange, RuleNondet, RuleSysState, RuleDirective,
	}
}

// Options configures [Run].
type Options struct {
	// Dir is the directory the package patterns are relative to. Empty means the current
	// directory.
	Dir string
	// Enforce makes findings a failure: [Result.ExitCode] is 1 and [Result.Err] is [ErrFindings].
	// Without it the run only reports, which is the default for game code. Framework code is
	// always enforced.
	Enforce bool
	// SkipScan leaves out the assembly scan and runs the source analyzers only. The scan compiles
	// every package twice; the analyzers alone are enough while editing.
	SkipScan bool
	// Tests extends the assembly scan to each package's test binary. The source analyzers never
	// look at test files.
	Tests bool
	// PGO names a CPU profile; the scan then repeats every build with it.
	PGO string
	// Targets overrides the targets. Empty means [FusingTargets]. The scan compiles for each one,
	// and the source analyzers check the files each one builds (see [Result.Builds]).
	Targets []Target
}

// Finding is one violation of a determinism rule.
type Finding struct {
	// Rule is one of the Rule constants.
	Rule string
	// Pos is where the finding is. A [RuleFMA] finding has a file and a line but no column: the
	// compiler attributes instructions to lines.
	Pos token.Position
	// Message says what is wrong.
	Message string
	// Suggestion says what to write instead. It is empty when there is no general fix.
	Suggestion string
	// Sites lists the instructions behind a [RuleFMA] finding, one per target, build and
	// enclosing function.
	Sites []FMASite
}

// Result is the outcome of a [Run].
type Result struct {
	// Findings are ordered by rule, in report order, then by position.
	Findings []Finding
	// Packages are the import paths that were checked.
	Packages []string
	// Checks are the names of the checks that ran, in report order: every rule, less fma when the
	// scan was skipped.
	Checks []string
	// Builds are the build selections the source analyzers checked, as GOOS/GOARCH: one per target,
	// and the environment's own when no target has its GOOS and GOARCH. Build constraints choose
	// a package's files, so a file is checked by every build that includes it.
	Builds []string
	// Targets are the names of the scanned targets; empty when the scan was skipped.
	Targets []string
	// Enforce is the mode the run was made in.
	Enforce bool
	// Dir is the absolute directory of the run; the report prints paths relative to it.
	Dir string
}

// Run checks the packages matching patterns: it runs every analyzer of [Analyzers] over their
// non-test source as each target builds it and, unless opts.SkipScan is set, compiles them for
// each target and collects the fused multiply-add instructions.
//
// The error is non-nil only when the check could not be made: a pattern matched nothing, a package
// does not compile, or no checked build includes any file of a package. Findings are not an error
// of Run; in enforce mode they are reported by [Result.Err] and [Result.ExitCode].
func Run(ctx context.Context, opts Options, patterns ...string) (*Result, error) {
	if len(patterns) == 0 {
		return nil, errors.New("vet: no package patterns")
	}

	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return nil, fmt.Errorf("vet: resolving the directory: %w", err)
	}

	res := &Result{Enforce: opts.Enforce, Dir: dir, Checks: reportOrder()}
	if opts.SkipScan {
		res.Checks = slices.DeleteFunc(res.Checks, func(rule string) bool { return rule == RuleFMA })
	}

	targets := opts.Targets
	if len(targets) == 0 {
		targets = FusingTargets()
	}

	if err = checkSource(ctx, res, targets, patterns); err != nil {
		return nil, err
	}

	if !opts.SkipScan {
		scanOpts := ScanOptions{Dir: dir, Targets: targets, Tests: opts.Tests, PGO: opts.PGO}

		scan, scanErr := ScanFMA(ctx, scanOpts, patterns...)
		if scanErr != nil {
			return nil, scanErr
		}

		for _, target := range targets {
			res.Targets = append(res.Targets, target.Name)
		}

		res.Findings = append(res.Findings, fmaFindings(scan.Sites, res.Targets)...)
	}

	sortFindings(res.Findings)

	return res, nil
}

// checkSource runs the source analyzers and the assembly check over the packages as every source
// build selects their files, and adds what they find to res once each.
func checkSource(ctx context.Context, res *Result, targets []Target, patterns []string) error {
	builds, err := sourceBuilds(ctx, res.Dir, targets)
	if err != nil {
		return err
	}

	// excluded counts the builds that include no file of a package.
	excluded := map[string]int{}
	seen := map[findingKey]bool{}

	for _, build := range builds {
		skipped, buildErr := checkBuild(ctx, res, build, patterns, seen)
		if buildErr != nil {
			return buildErr
		}

		for _, path := range skipped {
			excluded[path]++
		}
	}

	for _, path := range slices.Sorted(maps.Keys(excluded)) {
		if excluded[path] == len(builds) {
			return fmt.Errorf("vet: no checked build (%s) includes a file of %s", strings.Join(res.Builds, ", "), path)
		}
	}

	return nil
}

// checkBuild checks the packages as one build selects their files. It adds the packages and the
// findings seen does not hold yet to res, and returns the packages the build includes no file of.
func checkBuild(ctx context.Context, res *Result, build Target, patterns []string, seen map[findingKey]bool) (
	[]string, error,
) {
	pkgs, excluded, err := loadPackages(ctx, res.Dir, build, patterns)
	if err != nil {
		return nil, err
	}

	findings, err := analyze(pkgs)
	if err != nil {
		return nil, err
	}

	for _, pkg := range pkgs {
		if !slices.Contains(res.Packages, pkg.PkgPath) {
			res.Packages = append(res.Packages, pkg.PkgPath)
		}

		findings = append(findings, assemblyFindings(pkg)...)
	}

	for _, f := range findings {
		if key := keyOf(f); !seen[key] {
			seen[key] = true

			res.Findings = append(res.Findings, f)
		}
	}

	res.Builds = append(res.Builds, buildName(build))

	return excluded, nil
}

// sourceBuilds returns the build selections the source analyzers check: each target's, and the
// environment's own when no target has its GOOS and GOARCH. A cross build turns cgo off, so the
// environment's build is the one that sees a file that imports "C".
func sourceBuilds(ctx context.Context, dir string, targets []Target) ([]Target, error) {
	// Standard output only: the go command may warn on standard error.
	cmd := exec.CommandContext(ctx, "go", "env", "GOOS", "GOARCH")
	cmd.Dir = dir

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("vet: go env GOOS GOARCH: %w", err)
	}

	fields := strings.Fields(string(out))
	if len(fields) != 2 {
		return nil, fmt.Errorf("vet: go env GOOS GOARCH printed %q", out)
	}

	own := Target{Name: "environment", GOOS: fields[0], GOARCH: fields[1]}
	builds := slices.Clone(targets)

	if !slices.ContainsFunc(targets, func(t Target) bool { return t.GOOS == own.GOOS && t.GOARCH == own.GOARCH }) {
		builds = append(builds, own)
	}

	return builds, nil
}

// buildName renders a build selection as GOOS/GOARCH, with the GOAMD64 level when it has one.
func buildName(t Target) string {
	name := t.GOOS + "/" + t.GOARCH
	if t.GOAMD64 != "" {
		name += "/" + t.GOAMD64
	}

	return name
}

// findingKey identifies a finding across builds: the same file checked twice gives it twice.
type findingKey struct {
	rule, file, message string
	line, column        int
}

func keyOf(f Finding) findingKey {
	return findingKey{rule: f.Rule, file: f.Pos.Filename, message: f.Message, line: f.Pos.Line, column: f.Pos.Column}
}

// analyze runs every analyzer of [Analyzers] over pkgs and returns what they report.
func analyze(pkgs []*packages.Package) ([]Finding, error) {
	graph, err := checker.Analyze(Analyzers(), pkgs, nil)
	if err != nil {
		return nil, fmt.Errorf("vet: running the analyzers: %w", err)
	}

	var findings []Finding

	for _, act := range graph.Roots {
		if act.Err != nil {
			return nil, fmt.Errorf("vet: %s on %s: %w", act.Analyzer.Name, act.Package.PkgPath, act.Err)
		}

		for _, d := range act.Diagnostics {
			finding := Finding{Rule: act.Analyzer.Name, Pos: act.Package.Fset.Position(d.Pos), Message: d.Message}
			if len(d.SuggestedFixes) > 0 {
				finding.Suggestion = d.SuggestedFixes[0].Message
			}

			findings = append(findings, finding)
		}
	}

	return findings, nil
}

// loadPackages loads and type-checks the non-test files of the matched packages, as build selects
// them. Dependencies come from export data, so only the named packages are parsed. A package build
// includes no file of is left out, and its import path returned in excluded.
func loadPackages(ctx context.Context, dir string, build Target, patterns []string) (
	[]*packages.Package, []string, error,
) {
	cfg := &packages.Config{
		Mode:    packages.LoadSyntax | packages.NeedModule,
		Context: ctx,
		Dir:     dir,
		Env:     append(os.Environ(), build.env()...),
	}

	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, nil, fmt.Errorf("vet: loading packages for %s: %w", buildName(build), err)
	}

	if len(pkgs) == 0 {
		return nil, nil, fmt.Errorf("vet: no packages match %s", strings.Join(patterns, " "))
	}

	var (
		loaded   []*packages.Package
		excluded []string
		problems []string
	)

	for _, pkg := range pkgs {
		if len(pkg.GoFiles) == 0 && len(pkg.IgnoredFiles) > 0 {
			excluded = append(excluded, pkg.PkgPath)

			continue
		}

		for _, pkgErr := range pkg.Errors {
			problems = append(problems, pkgErr.Error())
		}

		loaded = append(loaded, pkg)
	}

	if len(problems) > 0 {
		const show = 10
		if len(problems) > show {
			problems = append(problems[:show], fmt.Sprintf("... and %d more", len(problems)-show))
		}

		return nil, nil, fmt.Errorf("vet: packages do not compile for %s:\n%s",
			buildName(build), strings.Join(problems, "\n"))
	}

	return loaded, excluded, nil
}

// assemblyFindings reports the assembly files of a package.
func assemblyFindings(pkg *packages.Package) []Finding {
	var findings []Finding

	for _, file := range pkg.OtherFiles {
		if ext := filepath.Ext(file); ext != ".s" && ext != ".S" {
			continue
		}

		findings = append(findings, Finding{
			Rule:       RuleAssembly,
			Pos:        token.Position{Filename: file},
			Message:    "hand-written assembly: the Go compiler does not see it, so no determinism check covers it",
			Suggestion: "write it in Go, or keep it out of the packages the simulation is built from",
		})
	}

	return findings
}

// fmaFindings groups the scanned instructions into one finding per source line. One line often
// holds several instructions: one per target, per function it was inlined into, and per build.
func fmaFindings(sites []FMASite, targets []string) []Finding {
	type lineKey struct {
		file string
		line int
	}

	byLine := map[lineKey][]FMASite{}

	var order []lineKey

	for _, site := range sites {
		key := lineKey{file: site.File, line: site.Line}
		if _, seen := byLine[key]; !seen {
			order = append(order, key)
		}

		byLine[key] = append(byLine[key], site)
	}

	findings := make([]Finding, 0, len(order))

	for _, key := range order {
		lineSites := byLine[key]

		findings = append(findings, Finding{
			Rule:    RuleFMA,
			Pos:     token.Position{Filename: key.file, Line: key.line},
			Message: "fused multiply-add: " + describeFusion(lineSites, targets),
			Suggestion: "round the product before it meets the add or subtract: float64(a*b) + c, or float32(a*b) + c " +
				"for float32 values; the conversion costs no instruction",
			Sites: lineSites,
		})
	}

	return findings
}

// describeFusion summarises the instructions on one source line: how many of which mnemonic each
// target has in the plain package build, and which other builds also fuse there. A line that fuses
// in no package build (a line of a test file, or one only a profile inlines) is described by the
// first build it does fuse in.
func describeFusion(sites []FMASite, targets []string) string {
	builds := buildsOf(sites)
	primary := builds[0]

	parts := make([]string, 0, len(targets))
	for _, target := range targets {
		parts = append(parts, target+" "+mnemonicCounts(sites, target, primary))
	}

	text := strings.Join(parts, "; ")

	switch {
	case primary != BuildPackage:
		text += " (in the " + strings.Join(builds, ", ") + " build only)"
	case len(builds) > 1:
		text += " (also in the " + strings.Join(builds[1:], ", ") + " build)"
	}

	return text
}

// buildsOf lists the builds the sites come from, in the order of [buildOrder].
func buildsOf(sites []FMASite) []string {
	var builds []string

	for _, site := range sites {
		if !slices.Contains(builds, site.Build) {
			builds = append(builds, site.Build)
		}
	}

	order := buildOrder()

	slices.SortFunc(builds, func(a, b string) int {
		return cmp.Compare(slices.Index(order, a), slices.Index(order, b))
	})

	return builds
}

// buildOrder ranks the builds of a scan: the plain package build first, as it is the one that
// ships.
func buildOrder() []string {
	return []string{BuildPackage, BuildPackage + pgoSuffix, BuildTestBinary, BuildTestBinary + pgoSuffix}
}

// mnemonicCounts renders the instructions one target has on a line in one build, as
// "2x FMADDD 1x FMSUBD", or "none".
func mnemonicCounts(sites []FMASite, target, build string) string {
	counts := map[string]int{}

	var mnemonics []string

	for _, site := range sites {
		if site.Target != target || site.Build != build {
			continue
		}

		if counts[site.Mnemonic] == 0 {
			mnemonics = append(mnemonics, site.Mnemonic)
		}

		counts[site.Mnemonic]++
	}

	if len(mnemonics) == 0 {
		return "none"
	}

	slices.Sort(mnemonics)

	for i, mnemonic := range mnemonics {
		mnemonics[i] = fmt.Sprintf("%dx %s", counts[mnemonic], mnemonic)
	}

	return strings.Join(mnemonics, " ")
}

func sortFindings(findings []Finding) {
	order := reportOrder()

	slices.SortStableFunc(findings, func(a, b Finding) int {
		return cmp.Or(
			cmp.Compare(slices.Index(order, a.Rule), slices.Index(order, b.Rule)),
			cmp.Compare(a.Pos.Filename, b.Pos.Filename),
			cmp.Compare(a.Pos.Line, b.Pos.Line),
			cmp.Compare(a.Pos.Column, b.Pos.Column),
			cmp.Compare(a.Message, b.Message),
		)
	})
}

// Count returns the number of findings of one rule.
func (r *Result) Count(rule string) int {
	n := 0

	for _, f := range r.Findings {
		if f.Rule == rule {
			n++
		}
	}

	return n
}

// Err returns [ErrFindings], wrapped with the count, when the run was made in enforce mode and
// has findings. In report mode it is always nil.
func (r *Result) Err() error {
	if !r.Enforce || len(r.Findings) == 0 {
		return nil
	}

	return fmt.Errorf("%w: %d", ErrFindings, len(r.Findings))
}

// ExitCode is the process exit status for the run: 1 in enforce mode with findings, 0 otherwise.
func (r *Result) ExitCode() int {
	if r.Err() != nil {
		return 1
	}

	return 0
}
