package host_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// telemetryPage is the documentation page of the host's telemetry, from this package.
var telemetryPage = filepath.Join("..", "..", "..", "docs", "cardinal", "telemetry.mdx")

// TestTheTelemetryPageNamesEveryMetric keeps docs/cardinal/telemetry.mdx and the host's metrics
// one list: the page's metrics table names every metric the host records and nothing else, and
// its traces section names every span. A metric added, renamed or removed fails here until the
// page says so.
func TestTheTelemetryPageNamesEveryMetric(t *testing.T) {
	t.Parallel()

	metrics, spans := hostTelemetryNames(t)
	require.NotEmpty(t, metrics)
	require.NotEmpty(t, spans)

	data, err := os.ReadFile(telemetryPage)
	require.NoError(t, err)

	page := string(data)

	// The first column of the table under "## Metrics": | `cardinal.tick.duration` | s | ... |
	table := regexp.MustCompile("(?m)^\\| `([a-z][a-z0-9_.]*)` \\|")
	documented := make([]string, 0, len(metrics))

	for _, m := range table.FindAllStringSubmatch(pageSection(t, page, "## Metrics"), -1) {
		documented = append(documented, m[1])
	}

	slices.Sort(documented)
	assert.Equal(t, metrics, documented, "the metrics table of %s", telemetryPage)

	traces := pageSection(t, page, "## Traces")
	for _, span := range spans {
		assert.Contains(t, traces, "`"+span+"`", "the traces section of %s does not name a span", telemetryPage)
	}
}

// hostTelemetryNames reads metrics.go and returns the values of its Metric constants, sorted,
// and of its span constants.
func hostTelemetryNames(t *testing.T) ([]string, []string) {
	t.Helper()

	file, err := parser.ParseFile(token.NewFileSet(), "metrics.go", nil, parser.SkipObjectResolution)
	require.NoError(t, err)

	var metrics, spans []string

	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}

		for _, spec := range gen.Specs {
			value, isValue := spec.(*ast.ValueSpec)
			if !isValue || len(value.Values) != len(value.Names) {
				continue
			}

			for i, name := range value.Names {
				lit, isLit := value.Values[i].(*ast.BasicLit)
				if !isLit || lit.Kind != token.STRING {
					continue
				}

				text, err := strconv.Unquote(lit.Value)
				require.NoError(t, err)

				switch {
				case strings.HasPrefix(name.Name, "Metric"):
					metrics = append(metrics, text)
				case strings.HasPrefix(name.Name, "span"):
					spans = append(spans, text)
				}
			}
		}
	}

	slices.Sort(metrics)

	return metrics, spans
}

// pageSection returns the part of page from the heading to the next heading of its level.
func pageSection(t *testing.T, page, heading string) string {
	t.Helper()

	start := strings.Index(page, "\n"+heading+"\n")
	require.GreaterOrEqual(t, start, 0, "%s has no %q", telemetryPage, heading)

	rest := page[start+len(heading)+2:]
	if end := strings.Index(rest, "\n## "); end >= 0 {
		rest = rest[:end]
	}

	return rest
}
