package vet

import (
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// directivePrefix starts the escape hatch comment:
//
//	//cardinal:allow <rule>[,<rule>...] <reason>
//
// The reason is mandatory. See the package comment for where the comment may go.
const directivePrefix = "//cardinal:allow"

// directive is one parsed //cardinal:allow comment.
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
		d.problem = "names no rule: write //cardinal:allow <rule> <reason>"

		return d, true
	}

	d.rules = strings.Split(fields[0], ",")
	// The reason may follow a second "//", the way a nolint explanation does.
	d.reason = strings.TrimSpace(strings.TrimPrefix(strings.Join(fields[1:], " "), "//"))

	for _, rule := range d.rules {
		if !slices.Contains(suppressibleRules(), rule) {
			d.problem = "names unknown rule " + strconv.Quote(rule) + ": the rules are " +
				strings.Join(suppressibleRules(), ", ")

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
	// lines maps a file and line to the rules allowed on that line.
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

// newAllowances collects the well-formed directives of the files under analysis.
func newAllowances(pass *analysis.Pass) *allowances {
	a := &allowances{fset: pass.Fset, lines: map[lineKey][]string{}}

	for _, file := range sourceFiles(pass) {
		tokFile := pass.Fset.File(file.Pos())
		src, _ := pass.ReadFile(tokFile.Name())

		a.collect(file, tokFile, src)
	}

	return a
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

// coveredLine returns the line a directive comment covers: its own when it trails code, and the
// one after its comment group when it stands on a line of its own.
func coveredLine(file *token.File, src []byte, group *ast.CommentGroup, c *ast.Comment) int {
	if standsAlone(file, src, c.Pos()) {
		return file.Line(group.End()) + 1
	}

	return file.Line(c.Pos())
}

// standsAlone reports whether only white space precedes pos on its line.
func standsAlone(file *token.File, src []byte, pos token.Pos) bool {
	start, end := file.Offset(file.LineStart(file.Line(pos))), file.Offset(pos)
	if end > len(src) {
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

	if slices.Contains(a.lines[lineKey{file: file, line: file.Line(pos)}], rule) {
		return true
	}

	for _, span := range a.spans {
		if span.pos <= pos && pos < span.end && slices.Contains(span.rules, rule) {
			return true
		}
	}

	return false
}

// newDirectiveAnalyzer reports malformed //cardinal:allow comments: an escape hatch that names no
// rule, an unknown rule, or no reason allows nothing, and saying so beats ignoring it silently.
func newDirectiveAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: RuleDirective,
		Doc:  "report //cardinal:allow comments that name no rule, an unknown rule, or no reason",
		Run: func(pass *analysis.Pass) (any, error) {
			for _, file := range sourceFiles(pass) {
				for _, group := range file.Comments {
					for _, c := range group.List {
						if d, ok := parseDirective(c); ok && d.problem != "" {
							pass.Report(analysis.Diagnostic{
								Pos: c.Pos(), End: c.End(), Category: RuleDirective,
								Message: "cardinal:allow " + d.problem,
							})
						}
					}
				}
			}

			return nil, nil
		},
	}
}
