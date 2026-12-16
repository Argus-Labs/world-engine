package vet

import (
	"fmt"
	"go/ast"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// directivePrefix starts the escape hatch comment:
//
//	//world:allow <rule>[,<rule>...] <reason>
//
// The reason is mandatory. See the package comment for where the comment may go.
const directivePrefix = "//world:allow"

// directive is one parsed //world:allow comment.
type directive struct {
	comment *ast.Comment
	rules   []string
	reason  string
	// problem is non-empty when the comment is malformed; it then allows nothing.
	problem string
}

// parseDirective reads a comment. The second result is false when it is not a directive at all.
func parseDirective(c *ast.Comment) (directive, bool) {
	rest, ok := strings.CutPrefix(c.Text, directivePrefix)
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
		return directive{}, false
	}

	d := directive{comment: c}

	fields := strings.Fields(rest)
	if len(fields) == 0 {
		d.problem = "names no rule: write //world:allow <rule> <reason>"

		return d, true
	}

	d.rules = strings.Split(fields[0], ",")
	// The reason may follow a second "//", the way a nolint explanation does.
	d.reason = strings.TrimSpace(strings.TrimPrefix(strings.Join(fields[1:], " "), "//"))

	for _, rule := range d.rules {
		if !slices.Contains(suppressibleRules, rule) {
			d.problem = "names unknown rule " + strconv.Quote(rule) + ": the rules are " +
				strings.Join(suppressibleRules, ", ")

			return d, true
		}
	}

	if d.reason == "" {
		d.problem = "gives no reason: say why " + strings.Join(d.rules, ", ") + " is safe here"
	}

	return d, true
}

// allowances answers whether a finding is covered by a directive.
type allowances struct {
	fset *token.FileSet
	// lines maps a file and physical line number to the rules allowed on that line.
	lines map[lineKey][]string
	// spans are whole functions and whole files.
	spans []allowedSpan
}

type lineKey struct {
	file *token.File
	line int
}

type allowedSpan struct {
	pos, end token.Pos
	rules    []string
}

// newAllowancesAnalyzer collects //world:allow directives once per package so the rule analyzers
// can share them via [analysis.Analyzer.Requires] without re-reading source files.
func newAllowancesAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name:       "allowances",
		Doc:        "collect //world:allow directives for determinism analyzers",
		Run:        runAllowances,
		ResultType: reflect.TypeFor[*allowances](),
	}
}

func runAllowances(pass *analysis.Pass) (any, error) {
	return newAllowances(pass)
}

// newAllowances collects the well-formed directives of the files under analysis.
func newAllowances(pass *analysis.Pass) (*allowances, error) {
	a := &allowances{fset: pass.Fset, lines: map[lineKey][]string{}}

	for _, file := range sourceFiles(pass) {
		tokFile := pass.Fset.File(file.Pos())

		src, err := pass.ReadFile(tokFile.Name())
		if err != nil {
			return nil, fmt.Errorf("vet: reading %s: %w", tokFile.Name(), err)
		}

		a.collect(file, tokFile, src)
	}

	return a, nil
}

// collect records the well-formed directives of one file: a whole function for one in its doc
// comment, the whole file for one above the package clause, and one line for any other.
func (a *allowances) collect(file *ast.File, tokFile *token.File, src []byte) {
	funcDocs := map[*ast.CommentGroup]*ast.FuncDecl{}

	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Doc != nil {
			funcDocs[fn.Doc] = fn
		}
	}

	for _, group := range file.Comments {
		for _, c := range group.List {
			d, ok := parseDirective(c)
			if !ok || d.problem != "" {
				continue
			}

			switch fn := funcDocs[group]; {
			case fn != nil:
				a.spans = append(a.spans, allowedSpan{pos: fn.Pos(), end: fn.End(), rules: d.rules})
			case group.End() < file.Package:
				a.spans = append(a.spans, allowedSpan{pos: file.FileStart, end: file.FileEnd, rules: d.rules})
			default:
				key := lineKey{file: tokFile, line: coveredLine(tokFile, src, group, c)}
				a.lines[key] = append(a.lines[key], d.rules...)
			}
		}
	}
}

// coveredLine returns the physical line a directive comment covers: its own when it trails code,
// and the one after its comment group when it stands on a line of its own.
func coveredLine(file *token.File, src []byte, group *ast.CommentGroup, c *ast.Comment) int {
	if standsAlone(file, src, c.Pos()) {
		return physicalLine(file, group.End()) + 1
	}

	return physicalLine(file, c.Pos())
}

// physicalLine returns the 1-based physical line of pos, ignoring //line directives.
func physicalLine(file *token.File, pos token.Pos) int {
	return file.PositionFor(pos, false).Line
}

// standsAlone reports whether only white space precedes pos on its physical line.
func standsAlone(file *token.File, src []byte, pos token.Pos) bool {
	line := physicalLine(file, pos)
	if line < 1 || line > file.LineCount() {
		return false
	}

	start, end := file.Offset(file.LineStart(line)), file.Offset(pos)
	if start < 0 || end < start || end > len(src) {
		return false
	}

	return strings.TrimSpace(string(src[start:end])) == ""
}

// allowed reports whether a directive covers a finding of rule at pos.
func (a *allowances) allowed(rule string, pos token.Pos) bool {
	file := a.fset.File(pos)
	if file == nil {
		return false
	}

	if slices.Contains(a.lines[lineKey{file: file, line: physicalLine(file, pos)}], rule) {
		return true
	}

	for _, span := range a.spans {
		if span.pos <= pos && pos < span.end && slices.Contains(span.rules, rule) {
			return true
		}
	}

	return false
}

// newDirectiveAnalyzer reports malformed //world:allow comments: an escape hatch that names no
// rule, an unknown rule, or no reason allows nothing, and saying so beats ignoring it silently.
func newDirectiveAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: RuleDirective,
		Doc:  "report //world:allow comments that name no rule, an unknown rule, or no reason",
		Run: func(pass *analysis.Pass) (any, error) {
			for _, file := range sourceFiles(pass) {
				for _, group := range file.Comments {
					for _, c := range group.List {
						if d, ok := parseDirective(c); ok && d.problem != "" {
							pass.Report(analysis.Diagnostic{
								Pos: c.Pos(), End: c.End(), Category: RuleDirective,
								Message: "world:allow " + d.problem,
							})
						}
					}
				}
			}

			return nil, nil
		},
	}
}
