package next_test

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	modulePath    = "github.com/argus-labs/world-engine"
	nextRoot      = modulePath + "/pkg/next"
	corePkg       = nextRoot + "/cardinal"
	coreInternal  = corePkg + "/internal/"
	immutablePkg  = modulePath + "/pkg/immutable"
	legacyCardnl  = modulePath + "/pkg/cardinal"
	listNonStdFmt = "{{if not .Standard}}{{.ImportPath}}{{end}}"
)

// goList runs `go list` with args and returns its non-empty output lines.
func goList(t *testing.T, args ...string) []string {
	t.Helper()

	cmd := exec.CommandContext(context.Background(), "go", append([]string{"list"}, args...)...)
	out, err := cmd.Output()
	require.NoError(t, err, "go list %v", args)

	var lines []string

	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}

	return lines
}

// TestNextDoesNotImportLegacyCardinal keeps pkg/next free of today's pkg/cardinal, including in
// tests, so the eventual rename over pkg/cardinal carries no hidden dependency on the old runtime.
func TestNextDoesNotImportLegacyCardinal(t *testing.T) {
	t.Parallel()

	deps := goList(t, "-deps", "-test", "-f", listNonStdFmt, "./...")
	require.NotEmpty(t, deps)

	for _, dep := range deps {
		// Test variants print as "path [path.test]"; the import path is the first field.
		path, _, _ := strings.Cut(dep, " ")
		assert.Falsef(t, path == legacyCardnl || strings.HasPrefix(path, legacyCardnl+"/"),
			"pkg/next must not depend on %s", path)
	}
}

// TestCoreImportsOnlyStdlibAndImmutable keeps the deterministic core free of I/O and third-party
// code: its transitive non-test dependencies are the standard library, pkg/immutable (with whatever
// pkg/immutable itself needs), and the core's own internal packages.
func TestCoreImportsOnlyStdlibAndImmutable(t *testing.T) {
	t.Parallel()

	allowed := map[string]struct{}{corePkg: {}}
	for _, dep := range goList(t, "-deps", "-f", listNonStdFmt, immutablePkg) {
		allowed[dep] = struct{}{}
	}

	for _, dep := range goList(t, "-deps", "-f", listNonStdFmt, corePkg) {
		if _, ok := allowed[dep]; ok || strings.HasPrefix(dep, coreInternal) {
			continue
		}

		assert.Failf(t, "forbidden core dependency", "%s must not depend on %s", corePkg, dep)
	}
}
