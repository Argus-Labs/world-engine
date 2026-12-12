//nolint:testpackage // Exercises the unexported clone command and the log lines it leads to.
package tui

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/pkg/worldscaffold"
)

// With --template-dir the clone step copies the template from that checkout, and says so: the
// template's directory, and the checkout the project builds against.
func TestCloneTemplateCmd_CopiesFromTheTemplateDir(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	require.NoError(t, err)

	target := filepath.Join(t.TempDir(), "mygame")

	m := NewWorldSetupModel(target, "bare").WithTemplateDir(filepath.Join(repoRoot, "pkg", "template"))
	bare, err := worldscaffold.GetTemplateByName("bare")
	require.NoError(t, err)

	m.selectedTemplate = bare

	msg, ok := m.cloneTemplateCmd()().(CloneFinishedMsg)
	require.True(t, ok)
	require.NoError(t, msg.Err)
	assert.Equal(t, repoRoot, msg.Origin.Checkout)
	assert.DirExists(t, filepath.Join(target, "shards", "game"))

	next, _ := m.handleCloneFinished(msg)
	logs := strings.Join(next.(WorldSetupModel).logs, "\n")
	assert.Contains(t, logs, "Template: "+filepath.Join(repoRoot, "pkg", "template", "bare-bone")+" (local)")
	assert.Contains(t, logs, "Builds against the World Engine checkout "+repoRoot)
	assert.Contains(t, logs, "world start")
}

// A clone names its source and commit; one of a branch, which only a CLI that is not a release
// clones, also says how to scaffold a checkout's templates instead.
func TestOriginLines(t *testing.T) {
	t.Parallel()

	const commit = "0123456789abcdef0123456789abcdef01234567"

	release := originLines(
		worldscaffold.Origin{Template: "https://example.com/we.git at v0.30.0", Commit: commit, Release: true},
	)
	assert.Equal(t, []string{"Template: https://example.com/we.git at v0.30.0, commit 0123456789ab"}, release)

	branch := originLines(worldscaffold.Origin{Template: "https://example.com/we.git at main", Commit: commit})
	require.Len(t, branch, 2)
	assert.Equal(t, "Template: https://example.com/we.git at main, commit 0123456789ab", branch[0])
	assert.Contains(t, branch[1], "--template-dir")

	local := originLines(
		worldscaffold.Origin{Template: "/src/we/pkg/template/basic", Checkout: "/src/we", Commit: commit},
	)
	require.Len(t, local, 3)
	assert.Equal(t, "Template: /src/we/pkg/template/basic (local)", local[0])
	assert.Contains(t, local[1], "/src/we at commit 0123456789ab")
}
