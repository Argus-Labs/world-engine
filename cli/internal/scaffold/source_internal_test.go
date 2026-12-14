package scaffold

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// templateRepo makes a git repository whose directory tmpl holds a template, commits it, and
// returns the repository's directory and the commit.
func templateRepo(t *testing.T) (*gogit.Repository, string, plumbing.Hash) {
	t.Helper()

	dir := t.TempDir()
	repo, err := gogit.PlainInit(dir, false)
	require.NoError(t, err)

	writeFiles(t, filepath.Join(dir, "tmpl"), map[string]string{
		"world.toml":            "organization = \"organization\"\nproject = \"project\"\n\n[[shards]]\nid = \"game\"\n",
		"shards/game/main.go":   "package main\n",
		"shards/game/game/x.go": "package game\n",
	})

	tree, err := repo.Worktree()
	require.NoError(t, err)

	_, err = tree.Add(".")
	require.NoError(t, err)

	head, err := tree.Commit("the template", &gogit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	return repo, dir, head
}

// writeFiles writes each file, by its slash-separated path under dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
}

func readGoMod(t *testing.T, dir string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	require.NoError(t, err)

	return string(data)
}

// A CLI that is not a release clones a branch, which moves: the project requires World Engine at
// the commit the template was cloned at, so that the template and the module are one revision.
func TestInstantiate_ABranchIsPinnedToTheClonedCommit(t *testing.T) {
	t.Parallel()

	repo, dir, head := templateRepo(t)
	require.NoError(
		t,
		repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), head)),
	)

	target := filepath.Join(t.TempDir(), "proj")
	origin, err := Instantiate(
		context.Background(),
		GameTemplate{URL: dir, Subdir: "tmpl"},
		Source{Ref: "main"},
		target,
	)
	require.NoError(t, err)

	assert.Contains(t, readGoMod(t, target), "require github.com/argus-labs/world-engine "+head.String()+"\n")
	assert.NotContains(t, readGoMod(t, target), "replace")
	assert.Equal(t, Origin{Template: dir + " at main", Commit: head.String()}, origin)
}

// A release tag is one revision already: the project requires the release.
func TestInstantiate_AReleaseTagIsRequiredAsItIs(t *testing.T) {
	t.Parallel()

	repo, dir, head := templateRepo(t)
	_, err := repo.CreateTag("v0.0.1", head, nil)
	require.NoError(t, err)

	target := filepath.Join(t.TempDir(), "proj")
	origin, err := Instantiate(
		context.Background(),
		GameTemplate{URL: dir, Subdir: "tmpl"},
		Source{Ref: "v0.0.1"},
		target,
	)
	require.NoError(t, err)

	assert.Contains(t, readGoMod(t, target), "require github.com/argus-labs/world-engine v0.0.1\n")
	assert.Equal(t, Origin{Template: dir + " at v0.0.1", Commit: head.String(), Release: true}, origin)
}

// fakeCheckout writes a World Engine module with a basic template that imports itself, the way
// the real templates do, and returns the module's directory.
func fakeCheckout(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"go.mod":                              "module github.com/argus-labs/world-engine\n\ngo 1.27.4\n",
		"templates/basic/world.toml":          "organization = \"organization\"\nproject = \"project\"\n\n[[shards]]\nid = \"game\"\n",
		"templates/basic/server/game/game.go": "package game\n",
		"templates/basic/server/main.go": "package main\n\nimport _ \"" +
			"github.com/argus-labs/world-engine/templates/basic/server/game\"\n",
	})

	return root
}

func TestSetupSourceAtTheEngineRoot(t *testing.T) {
	checkout := fakeCheckout(t)
	t.Chdir(checkout)
	assert.Equal(t, Source{Dir: ".", Ref: "main"}, SetupSource("", "main"))
	assert.Equal(t, Source{Dir: "another", Ref: "main"}, SetupSource("another", "main"))
	assert.Equal(t, Source{Ref: "v1.2.3"}, SetupSource("", "v1.2.3"))

	// A game or a directory with similarly named templates must not acquire
	// an absolute replacement pointing at the wrong module.
	game := t.TempDir()
	writeFiles(t, game, map[string]string{
		"go.mod":                     "module my-game\n",
		"templates/basic/world.toml": "",
	})
	t.Chdir(game)
	assert.Equal(t, Source{Ref: "main"}, SetupSource("", "main"))
}

// A local template is copied from the checkout, or from its templates directory, and the
// project builds against that checkout: World Engine is required at v0.0.0 and replaced with it.
func TestInstantiate_ALocalTemplateBuildsAgainstItsCheckout(t *testing.T) {
	t.Parallel()

	checkout := fakeCheckout(t)
	basic := GameTemplate{URL: "https://example.com/unused.git", Subdir: "templates/basic"}

	for _, dir := range []string{checkout, filepath.Join(checkout, "templates")} {
		target := filepath.Join(t.TempDir(), "mygame")
		origin, err := Instantiate(context.Background(), basic, Source{Dir: dir, Ref: "main"}, target)
		require.NoError(t, err, "from %s", dir)

		goMod := readGoMod(t, target)
		assert.Contains(t, goMod, "require github.com/argus-labs/world-engine v0.0.0\n")
		assert.Contains(t, goMod, "replace github.com/argus-labs/world-engine => "+checkout+"\n")

		req, err := EngineRequirement(target)
		require.NoError(t, err)
		assert.Equal(t, Requirement{Version: "v0.0.0", Replacement: checkout}, req)

		main, err := os.ReadFile(filepath.Join(target, "server", "main.go"))
		require.NoError(t, err)
		assert.Contains(t, string(main), `"mygame/server/game"`)

		toml, err := os.ReadFile(filepath.Join(target, "world.toml"))
		require.NoError(t, err)
		assert.Contains(t, string(toml), `project = "mygame"`)

		assert.Equal(
			t,
			Origin{Template: filepath.Join(checkout, "templates", "basic"), Checkout: checkout},
			origin,
			"a checkout with no git repository has no commit to show",
		)
	}
}

// A local template names the commit the checkout is at, read from git: here, this repository.
func TestInstantiate_ALocalTemplateNamesTheCheckoutsCommit(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	require.NoError(t, err)

	bare, err := GetTemplateByName("bare")
	require.NoError(t, err)

	target := filepath.Join(t.TempDir(), "mygame")
	origin, err := Instantiate(
		context.Background(),
		*bare,
		Source{Dir: filepath.Join(repoRoot, "templates")},
		target,
	)
	require.NoError(t, err)

	assert.Equal(t, repoRoot, origin.Checkout)
	assert.Equal(t, filepath.Join(repoRoot, "templates", "bare-bone"), origin.Template)

	head, err := exec.CommandContext(context.Background(), "git", "-C", repoRoot, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Skipf("no git repository to compare with: %v", err)
	}

	assert.Equal(t, strings.TrimSpace(string(head)), origin.Commit)
}

// A directory outside a World Engine checkout is refused, and leaves nothing behind: the project
// would build against a World Engine other than the one its template was written for.
func TestInstantiate_ALocalTemplateOutsideACheckoutIsRefused(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"basic/world.toml":          "organization = \"organization\"\nproject = \"project\"\n\n[[shards]]\nid = \"game\"\n",
		"basic/shards/game/main.go": "package main\n",
	})

	target := filepath.Join(t.TempDir(), "mygame")
	_, err := Instantiate(context.Background(), GameTemplate{Subdir: "templates/basic"}, Source{Dir: root}, target)
	require.ErrorContains(t, err, "is not inside a World Engine checkout")
	assert.NoDirExists(t, target)
}

// A template the directory does not hold is named in the error.
func TestInstantiate_ALocalTemplateThatIsMissingIsNamed(t *testing.T) {
	t.Parallel()

	target := filepath.Join(t.TempDir(), "mygame")
	_, err := Instantiate(context.Background(), GameTemplate{Subdir: "templates/multi-shard"},
		Source{Dir: fakeCheckout(t)}, target)
	require.ErrorContains(t, err, "no template 'multi-shard'")
	assert.NoDirExists(t, target)
}

// Before tidy, go.mod holds the branch or the commit a template was cloned at, which is what
// tidy's retry fetches.
func TestEngineRequirement_ReadsAVersionAsWritten(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"go.mod": "module mygame\n\ngo 1.27.4\n\n" +
		"require github.com/argus-labs/world-engine 0123456789abcdef0123456789abcdef01234567\n"})

	req, err := EngineRequirement(dir)
	require.NoError(t, err)
	assert.Equal(t, Requirement{Version: "0123456789abcdef0123456789abcdef01234567"}, req)
}

func TestLegacyTemplateCheckout(t *testing.T) {
	t.Parallel()
	checkout := t.TempDir()
	template := filepath.Join(checkout, "pkg", "template", "basic")
	require.NoError(t, os.MkdirAll(template, 0o750))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module github.com/argus-labs/world-engine\n"), 0o600),
	)
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(template, "world.toml"),
			[]byte("organization = \"studio\"\nproject = \"game\"\n[[shards]]\nid = \"game\"\n"),
			0o600,
		),
	)
	require.NoError(t, os.WriteFile(filepath.Join(template, "main.go"), []byte(`package main
import _ "github.com/argus-labs/world-engine/pkg/template/basic/shards/game/game"
`), 0o600))
	target := filepath.Join(t.TempDir(), "legacy")
	_, err := Instantiate(t.Context(), GameTemplate{Subdir: "templates/basic"}, Source{Dir: checkout}, target)
	require.NoError(t, err)
	source, err := os.ReadFile(filepath.Join(target, "main.go"))
	require.NoError(t, err)
	assert.Contains(t, string(source), `"legacy/shards/game/game"`)
}
