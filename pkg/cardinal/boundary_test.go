package cardinal_test

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	boundaryModule    = "github.com/argus-labs/world-engine"
	boundaryCore      = boundaryModule + "/pkg/cardinal"
	boundaryInternal  = boundaryCore + "/internal/"
	boundaryImmutable = boundaryModule + "/pkg/immutable"
)

// nonStandardDeps returns the import paths outside the standard library that pkg needs to build,
// itself included.
func nonStandardDeps(t *testing.T, pkg string) []string {
	t.Helper()

	cmd := exec.CommandContext(context.Background(),
		"go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", pkg)
	out, err := cmd.Output()
	require.NoError(t, err, "go list -deps %s", pkg)

	var deps []string

	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			deps = append(deps, line)
		}
	}

	return deps
}

// TestCoreImportsOnlyStdlibAndImmutable keeps the deterministic core free of I/O and third-party
// code: what it needs to build is the standard library, pkg/immutable (with whatever
// pkg/immutable itself needs), and the core's own internal packages. The packages around the core
// (journal, transport, host and the rest) are free to import more; the core is not.
func TestCoreImportsOnlyStdlibAndImmutable(t *testing.T) {
	t.Parallel()

	allowed := map[string]struct{}{boundaryCore: {}}
	for _, dep := range nonStandardDeps(t, boundaryImmutable) {
		allowed[dep] = struct{}{}
	}

	deps := nonStandardDeps(t, boundaryCore)
	require.NotEmpty(t, deps)

	for _, dep := range deps {
		if _, ok := allowed[dep]; ok || strings.HasPrefix(dep, boundaryInternal) {
			continue
		}

		assert.Failf(t, "forbidden core dependency", "%s must not depend on %s", boundaryCore, dep)
	}
}
