package vet

import (
	"context"
	"flag"
	"fmt"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Exit statuses of [Main].
const (
	exitClean    = 0
	exitFindings = 1
	exitFailed   = 2
)

// Main is the command-line form of [Run]: it parses flags and package patterns from args, writes
// the report to stdout and returns the exit status. The status is 0 when the run is clean or in
// report mode, 1 when it is in enforce mode and has findings, and 2 when the check could not be
// made.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var opts Options

	flags := flag.NewFlagSet("cardinal-vet", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.BoolVar(&opts.Enforce, "enforce", false, "exit with status 1 when there are findings (default: report only)")
	flags.BoolVar(&opts.SkipScan, "no-scan", false, "skip the assembly scan and run the source analyzers only")
	flags.BoolVar(&opts.Tests, "tests", false, "also scan the test binary of every package")
	flags.StringVar(&opts.PGO, "pgo", "", "repeat every scan build with this CPU `profile`")
	flags.StringVar(&opts.Dir, "C", "", "run in `dir` instead of the current directory")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "usage: cardinal-vet [flags] packages...")
		fmt.Fprintln(stderr, "Runs the named determinism checks over the simulation packages the patterns match.")
		fmt.Fprintln(stderr, "A clean run is not proof of replay: test replay on every architecture you deploy to.")
		flags.PrintDefaults()
	}

	if err := flags.Parse(args); err != nil {
		return exitFailed
	}

	if flags.NArg() == 0 {
		flags.Usage()

		return exitFailed
	}

	res, err := Run(ctx, opts, flags.Args()...)
	if err != nil {
		fmt.Fprintln(stderr, err)

		return exitFailed
	}

	if err = res.WriteReport(stdout); err != nil {
		fmt.Fprintln(stderr, err)

		return exitFailed
	}

	return res.ExitCode()
}

// WriteReport renders the result for a person: the findings grouped by rule, each with its source
// line and suggested fix, then a count per rule.
func (r *Result) WriteReport(w io.Writer) error {
	var b strings.Builder

	r.writeHeader(&b)

	sources := map[string][]string{}

	for _, rule := range reportOrder() {
		group := r.findingsOf(rule)
		if len(group) == 0 {
			continue
		}

		fmt.Fprintf(&b, "\n%s: %d\n", rule, len(group))

		// A fix every finding of the group shares is printed once, under the heading.
		shared := sharedSuggestion(group)
		if shared != "" {
			fmt.Fprintf(&b, "  fix: %s\n", shared)
		}

		for _, f := range group {
			r.writeFinding(&b, f, sourceLine(sources, f.Pos.Filename, f.Pos.Line), shared == "")
		}
	}

	r.writeSummary(&b)

	_, err := io.WriteString(w, b.String())
	if err != nil {
		return fmt.Errorf("vet: writing the report: %w", err)
	}

	return nil
}

// writeFinding prints one finding: where, what, the source line, and the fix when withFix is set.
func (r *Result) writeFinding(b *strings.Builder, f Finding, text string, withFix bool) {
	fmt.Fprintf(b, "  %s: %s\n", r.position(f.Pos), f.Message)

	if text != "" {
		fmt.Fprintf(b, "      | %s\n", text)
	}

	if functions := enclosingFunctions(f.Sites); len(functions) > 0 {
		fmt.Fprintf(b, "      in %s\n", strings.Join(functions, ", "))
	}

	// The compiler attributes a fused instruction to the line of the add or subtract. When that
	// line has no product, the product was computed elsewhere and carried here.
	if f.Rule == RuleFMA && text != "" && !strings.Contains(text, "*") {
		b.WriteString("      note: the product is not on this line: it arrives through a local, a field or " +
			"the argument of an inlined call. Round it where it is computed, or round the operand here\n")
	}

	if withFix && f.Suggestion != "" {
		fmt.Fprintf(b, "      fix: %s\n", f.Suggestion)
	}
}

// writeHeader says what was checked and how.
func (r *Result) writeHeader(b *strings.Builder) {
	mode := "report mode"
	if r.Enforce {
		mode = "enforce mode"
	}

	fmt.Fprintf(b, "cardinal vet: %s, %s\n", plural(len(r.Packages), "package"), mode)

	const show = 8

	for i, pkg := range r.Packages {
		if i == show {
			fmt.Fprintf(b, "  ... and %d more\n", len(r.Packages)-show)

			break
		}

		fmt.Fprintf(b, "  %s\n", pkg)
	}

	fmt.Fprintf(b, "checks: %s\n", strings.Join(r.Checks, ", "))
	fmt.Fprintf(b, "source builds: %s\n", strings.Join(r.Builds, ", "))

	if len(r.Targets) == 0 {
		b.WriteString("assembly scan: skipped\n")
	} else {
		fmt.Fprintf(b, "assembly scan: %s\n", strings.Join(r.Targets, ", "))
	}
}

func (r *Result) writeSummary(b *strings.Builder) {
	b.WriteString("\nsummary\n")

	for _, rule := range reportOrder() {
		fmt.Fprintf(b, "  %-10s %4d", rule, r.Count(rule))

		if rule == RuleFMA && r.Count(rule) > 0 {
			fmt.Fprintf(b, "   source lines; %s", r.instructionCounts())
		}

		b.WriteByte('\n')
	}

	fmt.Fprintf(b, "  %-10s %4d\n", "total", len(r.Findings))

	switch {
	case len(r.Findings) == 0:
		b.WriteString("no findings\n")
	case r.Enforce:
		b.WriteString("enforce mode: findings fail the run\n")
	default:
		b.WriteString("report mode: findings do not fail the run; pass --enforce to gate on them\n")
	}

	b.WriteString("a clean run is not proof of replay: test replay on every architecture you deploy to\n")
}

// instructionCounts totals the fused instructions of the plain package build per target, and says
// so when the scan also found instructions in other builds.
func (r *Result) instructionCounts() string {
	parts := make([]string, 0, len(r.Targets))
	otherBuilds := false

	for _, target := range r.Targets {
		n := 0

		for _, f := range r.Findings {
			for _, site := range f.Sites {
				switch {
				case site.Build != BuildPackage:
					otherBuilds = true
				case site.Target == target:
					n++
				}
			}
		}

		parts = append(parts, fmt.Sprintf("%s on %s", plural(n, "instruction"), target))
	}

	text := strings.Join(parts, ", ")
	if otherBuilds {
		text += " in the package build"
	}

	return text
}

func (r *Result) findingsOf(rule string) []Finding {
	var group []Finding

	for _, f := range r.Findings {
		if f.Rule == rule {
			group = append(group, f)
		}
	}

	return group
}

// position renders a position relative to the run directory when the file is under it.
func (r *Result) position(pos token.Position) string {
	name := pos.Filename
	if rel, err := filepath.Rel(r.Dir, name); err == nil && !strings.HasPrefix(rel, "..") {
		name = rel
	}

	switch {
	case pos.Line == 0:
		return name
	case pos.Column == 0:
		return fmt.Sprintf("%s:%d", name, pos.Line)
	default:
		return fmt.Sprintf("%s:%d:%d", name, pos.Line, pos.Column)
	}
}

func sharedSuggestion(group []Finding) string {
	first := group[0].Suggestion
	if len(group) < 2 {
		return ""
	}

	for _, f := range group[1:] {
		if f.Suggestion != first {
			return ""
		}
	}

	return first
}

// enclosingFunctions lists the functions the instructions of a finding sit in, by short name.
// After inlining these are the callers, which is often not where the line was written.
func enclosingFunctions(sites []FMASite) []string {
	var names []string

	for _, site := range sites {
		name := site.Symbol
		// Cut the import path, but not a path inside the brackets of a generic instantiation.
		head, _, _ := strings.Cut(name, "[")
		if slash := strings.LastIndexByte(head, '/'); slash >= 0 {
			name = name[slash+1:]
		}

		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}

	slices.Sort(names)

	return names
}

// sourceLine returns the trimmed text of a line, so the report shows the expression itself.
func sourceLine(cache map[string][]string, file string, line int) string {
	if line < 1 {
		return ""
	}

	lines, ok := cache[file]
	if !ok {
		if raw, err := os.ReadFile(file); err == nil {
			lines = strings.Split(string(raw), "\n")
		}

		cache[file] = lines
	}

	if line > len(lines) {
		return ""
	}

	return strings.TrimSpace(lines[line-1])
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}

	return fmt.Sprintf("%d %ss", n, noun)
}
