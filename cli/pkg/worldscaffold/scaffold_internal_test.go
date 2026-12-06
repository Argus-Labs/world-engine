package worldscaffold

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type SetupCloneTestSuite struct {
	suite.Suite
}

func TestSetupCloneTestSuite(t *testing.T) {
	suite.Run(t, new(SetupCloneTestSuite))
}

// -----------------------------------------------------------------------------
// cloneTemplate
// -----------------------------------------------------------------------------

func (s *SetupCloneTestSuite) TestInstantiateTemplate_DirectoryExists() {
	t := s.T()

	existingDir := filepath.Join(t.TempDir(), "exists")
	require.NoError(t, os.MkdirAll(existingDir, 0o755))

	// Will fail before git is called due to directory check
	err := InstantiateTemplate(context.Background(),
		"https://example.com/repo.git", "v0.0.1", existingDir, "")

	require.Error(t, err)
	assert.Equal(t, "Project named '"+existingDir+"' already exists in this directory, "+
		"please change the directory or use another name", err.Error())
}

// -----------------------------------------------------------------------------
// Scaffold
// -----------------------------------------------------------------------------

func (s *SetupCloneTestSuite) TestScaffold_DirectoryExists() {
	t := s.T()

	existingDir := filepath.Join(t.TempDir(), "exists")
	require.NoError(t, os.MkdirAll(existingDir, 0o755))

	// Scaffold clones first, so it fails on the existing-directory guard before
	// any network or toolchain call.
	tmpl := GameTemplate{
		Name:        "Basic Example",
		ShortName:   "basic",
		Description: "Simple example demonstrating core Cardinal concepts",
		URL:         "https://example.com/repo.git",
		Subdir:      "",
	}
	err := Scaffold(context.Background(), tmpl, existingDir)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
}

// -----------------------------------------------------------------------------
// copyTemplateDirectory
// -----------------------------------------------------------------------------

func (s *SetupCloneTestSuite) TestCopyTemplateDirectory_SkipsGitAndGitkeep() {
	t := s.T()

	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	// Setup source with .git and .gitkeep
	require.NoError(t, os.MkdirAll(filepath.Join(src, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, ".git", "config"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(src, ".gitkeep"), []byte(""), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(src, "main.go"), []byte("package main"), 0o644))

	require.NoError(t, copyTemplateDirectory(src, dst))

	// .git and .gitkeep should be skipped
	assert.NoDirExists(t, filepath.Join(dst, ".git"))
	assert.NoFileExists(t, filepath.Join(dst, ".gitkeep"))
	assert.FileExists(t, filepath.Join(dst, "main.go"))
}

func (s *SetupCloneTestSuite) TestCopyTemplateDirectory_PreservesSubdirectories() {
	t := s.T()

	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	// Create nested structure
	require.NoError(t, os.MkdirAll(filepath.Join(src, "pkg", "component"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "pkg", "component", "health.go"),
		[]byte("package component"), 0o644))

	require.NoError(t, copyTemplateDirectory(src, dst))

	assert.FileExists(t, filepath.Join(dst, "pkg", "component", "health.go"))
}

// -----------------------------------------------------------------------------
// skipGitArtifacts
// -----------------------------------------------------------------------------

func (s *SetupCloneTestSuite) TestSkipGitArtifacts_SkipsGitDir() {
	t := s.T()

	info, err := os.Stat(t.TempDir())
	require.NoError(t, err)

	skip, err := skipGitArtifacts(info, "/path/to/.git", "")
	require.NoError(t, err)
	assert.True(t, skip)
}

func (s *SetupCloneTestSuite) TestSkipGitArtifacts_SkipsGitkeep() {
	t := s.T()

	// Create a temp file to get file info
	tmpFile := filepath.Join(t.TempDir(), ".gitkeep")
	require.NoError(t, os.WriteFile(tmpFile, []byte(""), 0o644))

	info, err := os.Stat(tmpFile)
	require.NoError(t, err)

	skip, err := skipGitArtifacts(info, tmpFile, "")
	require.NoError(t, err)
	assert.True(t, skip)
}

func (s *SetupCloneTestSuite) TestSkipGitArtifacts_AllowsRegularFiles() {
	t := s.T()

	tmpFile := filepath.Join(t.TempDir(), "main.go")
	require.NoError(t, os.WriteFile(tmpFile, []byte("package main"), 0o644))

	info, err := os.Stat(tmpFile)
	require.NoError(t, err)

	skip, err := skipGitArtifacts(info, tmpFile, "")
	require.NoError(t, err)
	assert.False(t, skip)
}

// -----------------------------------------------------------------------------
// createGoModIn
// -----------------------------------------------------------------------------

func (s *SetupCloneTestSuite) TestCreateGoModIn_CreatesWhenMissing() {
	t := s.T()
	dir := t.TempDir()

	err := createGoModIn(dir, "example.com/mymod", "v0.18.0")
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	require.NoError(t, err)
	assert.Equal(t, "module example.com/mymod\n\ngo 1.27.4\n\n"+
		"require github.com/argus-labs/world-engine v0.18.0\n\n"+
		"tool github.com/argus-labs/world-engine/cli/cmd/world\n", string(data))
}

func (s *SetupCloneTestSuite) TestCreateGoModIn_SkipsWhenExists() {
	t := s.T()
	dir := t.TempDir()
	goModPath := filepath.Join(dir, "go.mod")
	require.NoError(t, os.WriteFile(goModPath, []byte("module keep.me\n"), 0o644))

	err := createGoModIn(dir, "example.com/ignored", "v0.18.0")
	require.NoError(t, err)

	data, err := os.ReadFile(goModPath)
	require.NoError(t, err)
	assert.Equal(t, "module keep.me\n", string(data))
}

// -----------------------------------------------------------------------------
// rewriteImportsIn
// -----------------------------------------------------------------------------

func (s *SetupCloneTestSuite) TestRewriteImportsIn_RewritesExampleImports() {
	t := s.T()
	dir := t.TempDir()

	src := `package x

import (
	c "github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/game"
)
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.go"), []byte(src), 0o644))

	err := rewriteImportsIn(dir, "example.com/mymod")
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(dir, "file.go"))
	require.NoError(t, err)

	// The engine's import is preserved and the template's is rewritten. The block is sorted
	// again: the module's path sorts before the engine's here.
	assert.Equal(t, `package x

import (
	"example.com/mymod/shards/game/game"
	c "github.com/argus-labs/world-engine/pkg/next/cardinal"
)
`, string(data))
}

// A generated file is compared byte for byte by `world gen --check`, so a rewritten import must
// end up where the generator would write it, whatever the project is called.
func (s *SetupCloneTestSuite) TestRewriteImportsIn_KeepsImportBlocksSorted() {
	t := s.T()

	const src = `package game

import (
	_ "embed"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
)

var _ = bridge.ModuleName + wire.Name
`

	for module, want := range map[string]string{
		// Sorts before the engine's path.
		"arena": `	"arena/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
`,
		// Sorts after it.
		"mygame": `	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"mygame/pkg/bridge"
`,
	} {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "wire.gen.go"), []byte(src), 0o644))
		require.NoError(t, rewriteImportsIn(dir, module))

		data, err := os.ReadFile(filepath.Join(dir, "wire.gen.go"))
		require.NoError(t, err)
		assert.Contains(t, string(data), "import (\n\t_ \"embed\"\n\n"+want+")\n", "module %s", module)
	}
}

// A file that does not parse is still rewritten: formatting is a courtesy, not a gate.
func (s *SetupCloneTestSuite) TestRewriteImportsIn_RewritesAFileThatDoesNotParse() {
	t := s.T()
	dir := t.TempDir()

	const src = "package x\n\nimport \"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/game\"\n\nfunc {\n"

	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.go"), []byte(src), 0o644))
	require.NoError(t, rewriteImportsIn(dir, "example.com/mymod"))

	data, err := os.ReadFile(filepath.Join(dir, "file.go"))
	require.NoError(t, err)
	assert.Equal(t, "package x\n\nimport \"example.com/mymod/shards/game/game\"\n\nfunc {\n", string(data))
}

func (s *SetupCloneTestSuite) TestRewriteImportsIn_PreservesUnrelatedImports() {
	t := s.T()
	dir := t.TempDir()

	src := `package x

import "fmt"

func main() { fmt.Println("hello") }
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.go"), []byte(src), 0o644))

	err := rewriteImportsIn(dir, "example.com/mymod")
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(dir, "file.go"))
	require.NoError(t, err)
	assert.Equal(t, src, string(data)) // unchanged
}

func (s *SetupCloneTestSuite) TestRewriteImportsIn_SkipsGitDirectory() {
	t := s.T()
	dir := t.TempDir()

	// Create a .git directory with a Go file (should be skipped)
	gitDir := filepath.Join(dir, ".git")
	require.NoError(t, os.MkdirAll(gitDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "hooks.go"), []byte(`package hooks
import "github.com/argus-labs/world-engine/pkg/template/basic/shards/game/game"
`), 0o644))

	// Run rewrite
	err := rewriteImportsIn(dir, "example.com/mymod")
	require.NoError(t, err)

	// .git file should be unchanged
	data, err := os.ReadFile(filepath.Join(gitDir, "hooks.go"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "world-engine/pkg/template") // Not rewritten
}

// -----------------------------------------------------------------------------
// prettifyGoToolError
// -----------------------------------------------------------------------------

func (s *SetupCloneTestSuite) TestPrettifyGoToolError_PrivateModule() {
	t := s.T()

	err := prettifyGoToolError("fatal: could not read Username: terminal prompts disabled")

	assert.Contains(t, err.Error(), "unable to fetch private module")
}

func (s *SetupCloneTestSuite) TestPrettifyGoToolError_SumDBLookup() {
	t := s.T()

	err := prettifyGoToolError("verifying module: sum.golang.org/lookup failed")

	assert.Contains(t, err.Error(), "unable to fetch private module")
}

func (s *SetupCloneTestSuite) TestPrettifyGoToolError_TruncatesMultiline() {
	t := s.T()

	err := prettifyGoToolError("first line error\nsecond line\nthird line")

	assert.Equal(t, "go mod tidy failed: first line error", err.Error())
}

func (s *SetupCloneTestSuite) TestPrettifyGoToolError_SingleLine() {
	t := s.T()

	err := prettifyGoToolError("some error message")

	assert.Equal(t, "go mod tidy failed: some error message", err.Error())
}

// A failure partway through instantiation must remove the partially-created
// target directory so the name stays retryable (uses a local git repo whose
// template has no world.toml, so it fails at the world.toml step after the
// directory has already been created).
func (s *SetupCloneTestSuite) TestInstantiateTemplate_CleansUpPartialOnFailure() {
	t := s.T()

	repoDir := t.TempDir()
	repo, err := gogit.PlainInit(repoDir, false)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "tmpl"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "tmpl", "main.go"), []byte("package main\n"), 0o600))

	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add(".")
	require.NoError(t, err)
	head, err := wt.Commit("init", &gogit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)
	_, err = repo.CreateTag("v0.0.1", head, nil)
	require.NoError(t, err)

	target := filepath.Join(t.TempDir(), "proj")
	err = InstantiateTemplate(context.Background(), repoDir, "v0.0.1", target, "tmpl")
	require.Error(t, err) // no world.toml in the template
	assert.Contains(t, err.Error(), "world.toml")
	assert.NoDirExists(t, target) // partial output cleaned up
}

func TestWriteAgentSkillsWritesBothLocationsAndKeepsExisting(t *testing.T) {
	dir := t.TempDir()

	custom := filepath.Join(dir, ".claude", "skills", "world-local-dev", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(custom), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(custom, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := writeAgentSkills(dir); err != nil {
		t.Fatal(err)
	}

	kept, _ := os.ReadFile(custom)
	if string(kept) != "mine" {
		t.Fatal("template's own skill was overwritten")
	}

	agents, err := os.ReadFile(filepath.Join(dir, ".agents", "skills", "world-local-dev", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}

	// The skill covers both halves of the loop: the game on Docker, and the generated files.
	for _, want := range []string{"name: world-local-dev", "world start", "world gen", "world replay"} {
		if !strings.Contains(string(agents), want) {
			t.Fatalf("skill content missing: %q", want)
		}
	}
}

func TestRewriteImports_RejectsSymlinkOutsideProject(t *testing.T) {
	t.Parallel()

	outside := filepath.Join(t.TempDir(), "outside.go")

	const source = "package main\nimport _ \"github.com/argus-labs/world-engine/pkg/template/example/pkg\"\n"
	require.NoError(t, os.WriteFile(outside, []byte(source), 0o600))
	project := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(project, "linked.go")))

	require.Error(t, rewriteImportsIn(project, "example.com/project"))

	data, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Equal(t, source, string(data))
}
