package combat_test

import (
	_ "embed"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The Rampage commit the manifest and the two lists beside it were taken from.
const rampageSHA = "5a9f898809d6f17e810495dc699f6ea6438fa2e6"

// What the Rampage package holds at that commit.
const (
	rampageTestFiles   = 100
	rampageTestFuncs   = 385
	rampageSourceFiles = 68
	portedSourceFiles  = 21
)

// Statuses of a manifest row.
const (
	statusPorted        = "ported"
	statusM12b          = "M12b"
	statusNotApplicable = "not applicable"
	portedAsPrefix      = "ported as "
	notApplicablePrefix = "not applicable: "
	fileRowTest         = "-"
	deferredNotePrefix  = "M12b-todo:"
)

//go:embed testdata/rampage_tests.tsv
var rampageTestsTSV string

//go:embed testdata/rampage_sources.tsv
var rampageSourcesTSV string

//go:embed testdata/manifest.tsv
var manifestTSV string

// manifestRow is one row of testdata/manifest.tsv.
type manifestRow struct {
	file, test, status, sources, note string
}

// kind is the row's status without what follows it: the test name or the reason.
func (r manifestRow) kind() string {
	switch {
	case r.status == statusM12b:
		return statusM12b
	case r.test == fileRowTest && r.status == statusPorted:
		return statusPorted
	case r.test != fileRowTest && strings.HasPrefix(r.status, portedAsPrefix):
		return statusPorted
	case strings.HasPrefix(r.status, notApplicablePrefix):
		return statusNotApplicable
	default:
		return ""
	}
}

// TestManifestCoversEveryRampageTest is the guard of testdata/manifest.tsv: every one of the 100
// Rampage test files and of the 385 test functions in them has exactly one row with a status, and
// every "ported as" names a test that exists in this package.
func TestManifestCoversEveryRampageTest(t *testing.T) {
	t.Parallel()

	require.Empty(t, checkManifest(manifestTSV, packageTestFuncs(t)))
}

// TestManifestGuardRejectsABrokenManifest checks the guard itself: it must object when a row is
// missing, when a status is not one of the three, and when a "ported as" names no test.
func TestManifestGuardRejectsABrokenManifest(t *testing.T) {
	t.Parallel()

	tests := packageTestFuncs(t)
	lines := strings.Split(strings.TrimSuffix(manifestTSV, "\n"), "\n")

	first := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "\t"+portedAsPrefix) })
	require.GreaterOrEqual(t, first, 0, "the manifest has no ported row to break")

	ported := strings.Split(lines[first], "\t")
	edit := func(column int, value string) string {
		cols := slices.Clone(ported)
		cols[column] = value

		return strings.Join(slices.Concat(lines[:first], []string{strings.Join(cols, "\t")}, lines[first+1:]), "\n")
	}

	for name, tc := range map[string]struct {
		manifest string
		want     string
	}{
		"a function row removed": {
			manifest: strings.Join(slices.Concat(lines[:first], lines[first+1:]), "\n"),
			want:     ported[0] + " " + ported[1] + ": no row",
		},
		"a file row removed": {
			manifest: strings.Join(slices.DeleteFunc(slices.Clone(lines), func(l string) bool {
				return strings.HasPrefix(l, ported[0]+"\t"+fileRowTest+"\t")
			}), "\n"),
			want: ported[0] + ": no row for the file",
		},
		"a status left out":          {manifest: edit(2, ""), want: "status"},
		"a status that is not one":   {manifest: edit(2, "TODO"), want: "status"},
		"ported as a test not there": {manifest: edit(2, portedAsPrefix+"TestNoSuchTest"), want: "TestNoSuchTest"},
		"no source file":             {manifest: edit(3, ""), want: "no source file"},
		"a row twice": {
			manifest: strings.Join(append(slices.Clone(lines), lines[first]), "\n"),
			want:     "twice",
		},
		"another commit": {
			manifest: strings.Replace(manifestTSV, rampageSHA, strings.Repeat("0", len(rampageSHA)), 1),
			want:     "rampage-sha",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			problems := checkManifest(tc.manifest, tests)
			require.NotEmpty(t, problems)
			require.Contains(t, strings.Join(problems, "\n"), tc.want)
		})
	}
}

// TestPortedTestsAlwaysRun keeps "ported as <Test>" honest: the manifest guard only checks that the
// test exists, so no test file of this package may sit behind a build constraint and no test may
// skip itself.
func TestPortedTestsAlwaysRun(t *testing.T) {
	t.Parallel()

	for name, file := range parseTestFiles(t) {
		for _, group := range file.Comments {
			for _, comment := range group.List {
				if strings.HasPrefix(comment.Text, "//go:build") || strings.HasPrefix(comment.Text, "// +build") {
					t.Errorf("%s: carries the build constraint %q, so its tests may not run", name, comment.Text)
				}
			}
		}

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			if sel, isSel := call.Fun.(*ast.SelectorExpr); isSel && strings.HasPrefix(sel.Sel.Name, "Skip") {
				t.Errorf("%s: calls %s, so a test may not run", name, sel.Sel.Name)
			}

			return true
		})
	}
}

// parseTestFiles parses every test file of this directory, of both the combat and the combat_test
// package, by file name.
func parseTestFiles(t *testing.T) map[string]*ast.File {
	t.Helper()

	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	files := map[string]*ast.File{}
	fset := token.NewFileSet()

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, entry.Name(), nil, parser.SkipObjectResolution|parser.ParseComments)
		require.NoError(t, err)

		files[entry.Name()] = file
	}

	return files
}

// packageTestFuncs returns the name of every top-level Test function in this directory's test
// files, in both the combat and the combat_test package.
func packageTestFuncs(t *testing.T) map[string]bool {
	t.Helper()

	funcs := map[string]bool{}

	for _, file := range parseTestFiles(t) {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") {
				funcs[fn.Name.Name] = true
			}
		}
	}

	return funcs
}

// checkManifest returns everything wrong with a manifest, given the test functions that exist in
// this package. An empty result means the manifest is complete and consistent.
func checkManifest(manifest string, packageTests map[string]bool) []string {
	var problems []string

	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	listing, files := parseRampageTests()
	if len(files) != rampageTestFiles || countTests(listing) != rampageTestFuncs {
		report("testdata/rampage_tests.tsv lists %d files and %d tests, want %d and %d",
			len(files), countTests(listing), rampageTestFiles, rampageTestFuncs)
	}

	sources := parseRampageSources()
	if len(sources) != rampageSourceFiles || countPorted(sources) != portedSourceFiles {
		report("testdata/rampage_sources.tsv lists %d files, %d of them ported, want %d and %d",
			len(sources), countPorted(sources), rampageSourceFiles, portedSourceFiles)
	}

	if !strings.Contains(manifest, "\n# rampage-sha: "+rampageSHA+"\n") {
		report("the manifest's header does not carry \"# rampage-sha: %s\"", rampageSHA)
	}

	rows := map[string]manifestRow{} // "file test" -> row

	for line := range strings.SplitSeq(manifest, "\n") {
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "file\t") {
			continue
		}

		cols := strings.Split(line, "\t")
		if len(cols) != 5 {
			report("row %q has %d columns, want 5", line, len(cols))
			continue
		}

		row := manifestRow{file: cols[0], test: cols[1], status: cols[2], sources: cols[3], note: cols[4]}
		key := row.file + " " + row.test

		if _, dup := rows[key]; dup {
			report("%s: listed twice", key)
		}

		if tests, known := listing[row.file]; !known || (row.test != fileRowTest && !slices.Contains(tests, row.test)) {
			report("%s: not a test of the Rampage package at %s", key, rampageSHA)
			continue
		}

		rows[key] = row
		problems = append(problems, checkRow(row, sources, packageTests)...)
	}

	for _, file := range files {
		fileRow, hasFileRow := rows[file+" "+fileRowTest]
		if !hasFileRow {
			report("%s: no row for the file", file)
		}

		kinds := map[string]int{}

		for _, test := range listing[file] {
			row, ok := rows[file+" "+test]
			if !ok {
				report("%s %s: no row", file, test)
				continue
			}

			kinds[row.kind()]++
		}

		if want := fileKind(kinds); hasFileRow && fileRow.kind() != "" && fileRow.kind() != want {
			report("%s: the file is %q but its functions make it %q", file, fileRow.status, want)
		}
	}

	return problems
}

// checkRow returns what is wrong with one row on its own.
func checkRow(row manifestRow, sources map[string]bool, packageTests map[string]bool) []string {
	var problems []string

	report := func(format string, args ...any) {
		problems = append(problems, row.file+" "+row.test+": "+fmt.Sprintf(format, args...))
	}

	switch row.kind() {
	case "":
		report("status %q is not one of \"ported as <Test>\", \"not applicable: <reason>\", \"M12b\"", row.status)
	case statusPorted:
		if name := strings.TrimPrefix(row.status, portedAsPrefix); row.test != fileRowTest && !packageTests[name] {
			report("ported as %s, which is not a test of this package", name)
		}
	case statusNotApplicable:
		if reason := strings.TrimPrefix(row.status, notApplicablePrefix); len(strings.Fields(reason)) < 3 {
			report("the reason %q is too short to check", reason)
		}
	}

	if strings.Contains(row.note, deferredNotePrefix) && row.kind() != statusPorted {
		report("only a ported row can leave an assertion to M12b")
	}

	var covered, uncovered, outside int

	for source := range strings.SplitSeq(row.sources, ",") {
		isPorted, inPackage := sources[source]

		switch {
		case source == "":
		case strings.Contains(source, "/"):
			outside++
		case !inPackage:
			report("source %q is not a source file of the Rampage package", source)
		case isPorted:
			covered++
		default:
			uncovered++
		}
	}

	switch {
	case covered+uncovered+outside == 0 && (row.test != fileRowTest || row.kind() != statusNotApplicable):
		report("no source file")
	case row.test == fileRowTest:
	case row.kind() == statusM12b && uncovered == 0:
		report("M12b, but none of its sources %q is outside the port", row.sources)
	case row.kind() == statusPorted && covered+outside == 0:
		report("ported, but none of its sources %q is in the port", row.sources)
	}

	return problems
}

// fileKind derives a file's status from the statuses of its functions.
func fileKind(kinds map[string]int) string {
	switch {
	case kinds[statusM12b] > 0:
		return statusM12b
	case kinds[statusPorted] > 0:
		return statusPorted
	default:
		return statusNotApplicable
	}
}

// parseRampageTests reads testdata/rampage_tests.tsv: the tests of each file, and the files in
// order.
func parseRampageTests() (map[string][]string, []string) {
	listing := map[string][]string{}

	var files []string

	for line := range strings.SplitSeq(rampageTestsTSV, "\n") {
		file, test, ok := strings.Cut(line, "\t")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}

		if _, seen := listing[file]; !seen {
			listing[file] = nil

			files = append(files, file)
		}

		if test != fileRowTest {
			listing[file] = append(listing[file], test)
		}
	}

	return listing, files
}

// parseRampageSources reads testdata/rampage_sources.tsv: for each source file of the Rampage
// package, whether the port covers it.
func parseRampageSources() map[string]bool {
	sources := map[string]bool{}

	for line := range strings.SplitSeq(rampageSourcesTSV, "\n") {
		file, status, ok := strings.Cut(line, "\t")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}

		sources[file] = status == statusPorted
	}

	return sources
}

func countTests(listing map[string][]string) int {
	n := 0
	for _, tests := range listing {
		n += len(tests)
	}

	return n
}

func countPorted(sources map[string]bool) int {
	n := 0

	for _, ported := range sources {
		if ported {
			n++
		}
	}

	return n
}
