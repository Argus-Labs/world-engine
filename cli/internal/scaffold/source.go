package scaffold

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"

	"github.com/argus-labs/world-engine/cli/internal/version"
)

// Source is where a template is taken from.
type Source struct {
	// Dir is a local template root: a World Engine checkout, or its templates directory. The
	// template is copied from it, and the project builds against the checkout it is in. When Dir
	// is empty, the template is cloned from its repository at Ref.
	Dir string
	// Ref is the tag or branch a template is cloned at: the World Engine release this binary was
	// built from, or main for a build that is not a release (see version.WorldEngine).
	Ref string
}

// SetupSource keeps a development CLI and its starter on the same revision
// when run at the engine root. An explicit path or a release takes precedence.
func SetupSource(dir, ref string) Source {
	if dir == "" && ref == version.DevWorldEngine {
		if data, err := os.ReadFile("go.mod"); err == nil && modfile.ModulePath(data) == worldEngineModule {
			dir = "."
		}
	}

	return Source{Dir: dir, Ref: ref}
}

// Origin says where a scaffolded project's template came from, for `world setup` to show.
type Origin struct {
	// Template is where the template was taken from: the repository and the ref it was cloned
	// at, or the local directory it was copied from.
	Template string
	// Commit is the commit the template was taken at: the clone's, or the HEAD of the local
	// checkout. It is empty when a local checkout's HEAD cannot be read.
	Commit string
	// Checkout is the World Engine checkout the project's go.mod replaces World Engine with, for
	// a local template. It is empty for a cloned one.
	Checkout string
	// Release reports whether the template was cloned at a release tag. A clone of a branch is
	// pinned to the commit it was cloned at instead.
	Release bool
}

// instantiate does the clone + project setup into targetDir. Instantiate owns the existence
// check and the failure cleanup.
func instantiate(ctx context.Context, url, ref, targetDir, subdir string) (Origin, error) {
	// Clone to temp directory
	tempDir, err := os.MkdirTemp("", "world-cli-clone-*")
	if err != nil {
		return Origin{}, fmt.Errorf("failed to create temp directory: %w", err)
	}
	defer removeAll(ctx, tempDir)

	// Clone with tag/branch fallback (git --branch resolves both tags and branches)
	cloneOpts := &gogit.CloneOptions{
		URL:           url,
		Depth:         1,
		SingleBranch:  true,
		ReferenceName: plumbing.NewTagReferenceName(ref),
	}

	repo, err := gogit.PlainCloneContext(ctx, tempDir, false, cloneOpts)
	if err != nil {
		if _, noMatch := errors.AsType[gogit.NoMatchingRefSpecError](err); errors.Is(
			err, plumbing.ErrReferenceNotFound,
		) || noMatch {
			cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(ref)
			repo, err = gogit.PlainCloneContext(ctx, tempDir, false, cloneOpts)
		}
	}

	if err != nil {
		return Origin{}, fmt.Errorf("failed to clone repository from %s: %w", url, err)
	}

	head, err := repo.Head()
	if err != nil {
		return Origin{}, fmt.Errorf("failed to read the commit cloned from %s: %w", url, err)
	}

	origin := Origin{
		Template: url + " at " + ref,
		Commit:   head.Hash().String(),
		Release:  semver.IsValid(ref),
	}

	// A branch moves: the module is required at the commit the template came from, which go mod
	// tidy turns into that commit's version.
	required := ref
	if !origin.Release {
		required = origin.Commit
	}

	// Determine source path
	srcPath := tempDir
	if subdir != "" {
		srcPath = filepath.Join(tempDir, subdir)
		if _, err := os.Stat(srcPath); errors.Is(err, fs.ErrNotExist) && strings.HasPrefix(subdir, "templates/") {
			srcPath = filepath.Join(tempDir, "pkg", "template", path.Base(subdir))
		}

		if _, err := os.Stat(srcPath); errors.Is(err, fs.ErrNotExist) {
			return Origin{}, fmt.Errorf("subdirectory '%s' not found in repository", subdir)
		}
	}

	return origin, setupProject(srcPath, targetDir, required, "")
}

// instantiateLocal copies the template from the local template root into targetDir and sets the
// project up to build against the World Engine checkout the root is in.
func instantiateLocal(root, targetDir, subdir string) (Origin, error) {
	srcPath, err := localTemplateDir(root, subdir)
	if err != nil {
		return Origin{}, err
	}

	checkout, err := engineCheckout(srcPath)
	if err != nil {
		return Origin{}, err
	}

	origin := Origin{Template: srcPath, Commit: headCommit(checkout), Checkout: checkout}

	return origin, setupProject(srcPath, targetDir, localEngineVersion, checkout)
}

// localTemplateDir finds the template subdir names (templates/<name>) under root, which is a
// World Engine checkout or its template root, and returns its absolute path.
func localTemplateDir(root, subdir string) (string, error) {
	name := path.Base(subdir)

	candidates := []string{
		filepath.Join(root, filepath.FromSlash(subdir)),
		filepath.Join(root, name),
		filepath.Join(root, "pkg", "template", name),
	}
	for _, dir := range candidates {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			abs, err := filepath.Abs(dir)
			if err != nil {
				return "", fmt.Errorf("failed to resolve %s: %w", dir, err)
			}

			return abs, nil
		}
	}

	return "", fmt.Errorf("no template '%s' in %s: pass a World Engine checkout or its templates directory",
		name, root)
}

// engineCheckout returns the root of the World Engine module that dir is in: the nearest
// directory at or above dir whose go.mod declares it.
func engineCheckout(dir string) (string, error) {
	for at := dir; ; {
		data, err := os.ReadFile(filepath.Join(at, "go.mod"))
		if err == nil && modfile.ModulePath(data) == worldEngineModule {
			return at, nil
		}

		parent := filepath.Dir(at)
		if parent == at {
			return "", fmt.Errorf("%s is not inside a World Engine checkout: a local template builds against "+
				"the World Engine it is part of, which is the module %s", dir, worldEngineModule)
		}

		at = parent
	}
}

// headCommit returns the commit checked out in the git repository dir is in, or "" when there is
// none to read. A linked worktree reads its refs from the repository's common directory.
func headCommit(dir string) string {
	repo, err := gogit.PlainOpenWithOptions(
		dir,
		&gogit.PlainOpenOptions{DetectDotGit: true, EnableDotGitCommonDir: true},
	)
	if err != nil {
		return ""
	}

	head, err := repo.Head()
	if err != nil {
		return ""
	}

	return head.Hash().String()
}
