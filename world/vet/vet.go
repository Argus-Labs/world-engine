package vet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/build"
	"go/parser"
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
// it, so no analyzer can vouch for what it computes.
const RuleAssembly = "assembly"

// ruleReportOrder is the order rules appear in a report.
//
//nolint:gochecknoglobals // read-only report rule ordering
var ruleReportOrder = []string{RuleAssembly, RuleMapRange, RuleNondet, RuleSysState, RuleDirective}

// ruleReportRank maps each rule name to its position in ruleReportOrder.
//
//nolint:gochecknoglobals // read-only report rule rank table
var ruleReportRank = map[string]int{
	RuleAssembly:  0,
	RuleMapRange:  1,
	RuleNondet:    2,
	RuleSysState:  3,
	RuleDirective: 4,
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
	// Targets overrides the builds checked. Empty means [DefaultTargets]. The source analyzers
	// check the files each one builds (see [Result.Builds]).
	Targets []Target
}

// Finding is one violation of a determinism rule.
type Finding struct {
	// Rule is one of the Rule constants.
	Rule string
	// Pos is where the finding is. A [RuleAssembly] finding has a file only.
	Pos token.Position
	// Message says what is wrong.
	Message string
	// Suggestion says what to write instead. It is empty when there is no general fix.
	Suggestion string
}

// Result is the outcome of a [Run].
type Result struct {
	// Findings are ordered by rule, in report order, then by position.
	Findings []Finding
	// Packages are the import paths that were checked.
	Packages []string
	// Checks are the names of the checks that ran, in report order.
	Checks []string
	// Builds are the build selections the source analyzers checked, as GOOS/GOARCH: one per target,
	// and the environment's own when no target has its GOOS and GOARCH. Build constraints choose
	// a package's files, so a file is checked by every build that includes it.
	Builds []string
	// Enforce is the mode the run was made in.
	Enforce bool
	// Dir is the absolute directory of the run; the report prints paths relative to it.
	Dir string
}

// Run checks the packages matching patterns: it runs every analyzer of [Analyzers] over their
// non-test source as each target builds it, and reports their assembly files.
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

	res := &Result{Enforce: opts.Enforce, Dir: dir, Checks: slices.Clone(ruleReportOrder)}

	targets := opts.Targets
	if len(targets) == 0 {
		targets = DefaultTargets()
	}

	if err = checkSource(ctx, res, targets, patterns); err != nil {
		return nil, err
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

		cgo, cgoErr := cgoFindings(pkg, build)
		if cgoErr != nil {
			return nil, cgoErr
		}

		findings = append(findings, cgo...)
	}

	excludedPaths := make([]string, 0, len(excluded))
	for _, pkg := range excluded {
		excludedPaths = append(excludedPaths, pkg.PkgPath)

		cgo, cgoErr := cgoFindings(pkg, build)
		if cgoErr != nil {
			return nil, cgoErr
		}

		findings = append(findings, cgo...)
	}

	for _, f := range findings {
		if key := keyOf(f); !seen[key] {
			seen[key] = true

			res.Findings = append(res.Findings, f)
		}
	}

	res.Builds = append(res.Builds, buildName(build))

	return excludedPaths, nil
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

// buildName renders a build selection as GOOS/GOARCH.
func buildName(t Target) string {
	return t.GOOS + "/" + t.GOARCH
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
// includes no file of is returned in excluded so its ignored cgo files can still be inspected.
func loadPackages(ctx context.Context, dir string, build Target, patterns []string) (
	[]*packages.Package, []*packages.Package, error,
) {
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedImports | packages.NeedTypes | packages.NeedTypesSizes |
			packages.NeedSyntax | packages.NeedTypesInfo | packages.NeedModule,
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
		excluded []*packages.Package
		problems []string
	)

	for _, pkg := range pkgs {
		if len(pkg.GoFiles) == 0 && len(pkg.IgnoredFiles) > 0 {
			excluded = append(excluded, pkg)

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

// cgoFindings reports imports of "C" (including raw-string `C`) in pkg's original non-test Go
// files for target. go/packages parses cgo-preprocessed CompiledGoFiles, which strip import "C",
// and cross builds disable cgo so cgo files land in IgnoredFiles. Checking the original source
// files closes both gaps while still honoring //world:allow nondet directives.
func cgoFindings(pkg *packages.Package, target Target) ([]Finding, error) {
	compiled := make(map[string]struct{}, len(pkg.CompiledGoFiles))
	for _, f := range pkg.CompiledGoFiles {
		compiled[f] = struct{}{}
	}

	var candidates []string

	for _, f := range pkg.GoFiles {
		if _, ok := compiled[f]; !ok && isNonTestGoFile(f) {
			candidates = append(candidates, f)
		}
	}

	if len(pkg.IgnoredFiles) > 0 {
		bctx := build.Default
		bctx.GOOS = target.GOOS
		bctx.GOARCH = target.GOARCH
		bctx.CgoEnabled = true

		for _, f := range pkg.IgnoredFiles {
			if !isNonTestGoFile(f) {
				continue
			}

			if matched, err := bctx.MatchFile(filepath.Dir(f), filepath.Base(f)); err == nil && matched {
				candidates = append(candidates, f)
			}
		}
	}

	var findings []Finding

	for _, path := range candidates {
		fileFindings, err := cgoFileFindings(path)
		if err != nil {
			return nil, err
		}

		findings = append(findings, fileFindings...)
	}

	return findings, nil
}

func isNonTestGoFile(path string) bool {
	return filepath.Ext(path) == ".go" && !strings.HasSuffix(path, "_test.go")
}

func cgoFileFindings(path string) ([]Finding, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("vet: reading %s: %w", path, err)
	}

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("vet: parsing %s: %w", path, err)
	}

	imps := cgoImports(file)
	if len(imps) == 0 {
		return nil, nil
	}

	allow := &allowances{fset: fset, lines: map[lineKey][]string{}}
	allow.collect(file, fset.File(file.Pos()), src)

	var findings []Finding

	for _, imp := range imps {
		if allow.allowed(RuleNondet, imp.Pos()) {
			continue
		}

		findings = append(findings, Finding{
			Rule:       RuleNondet,
			Pos:        fset.Position(imp.Pos()),
			Message:    msgCgo,
			Suggestion: fixCgo,
		})
	}

	return findings, nil
}

func sortFindings(findings []Finding) {
	slices.SortStableFunc(findings, func(a, b Finding) int {
		return cmp.Or(
			cmp.Compare(ruleRank(a.Rule), ruleRank(b.Rule)),
			cmp.Compare(a.Pos.Filename, b.Pos.Filename),
			cmp.Compare(a.Pos.Line, b.Pos.Line),
			cmp.Compare(a.Pos.Column, b.Pos.Column),
			cmp.Compare(a.Message, b.Message),
		)
	})
}

func ruleRank(rule string) int {
	if rank, ok := ruleReportRank[rule]; ok {
		return rank
	}

	return -1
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
