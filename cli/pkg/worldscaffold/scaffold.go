package worldscaffold

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"go/format"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	copydir "github.com/otiai10/copy"
	"github.com/rotisserie/eris"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"

	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
	"github.com/argus-labs/world-engine/cli/pkg/version"
)

const worldEngineExamplePrefix = "github.com/argus-labs/world-engine/pkg/template/"

// worldEngineModule is the module the templates are part of, and every project requires.
const worldEngineModule = "github.com/argus-labs/world-engine"

// localEngineVersion is the World Engine version a project scaffolded from a local template
// requires. A replace directive points the module at the checkout, so the version names nothing.
const localEngineVersion = "v0.0.0"

// cardinalPackage is the import path of the Cardinal framework every template is built on. Tidy
// names it to `go get` when the module cannot be resolved.
const cardinalPackage = "github.com/argus-labs/world-engine/pkg/cardinal"

//go:embed templates/go_mod_template
var goModTemplate string

// localDevSkill is written into every new project so coding agents know the world CLI.
//
//go:embed templates/skills/world-local-dev/SKILL.md
var localDevSkill string

// skillDirs are the per-agent skill locations: Claude Code and the .agents convention (Codex).
//
//nolint:gochecknoglobals // fixed list
var skillDirs = []string{".claude/skills/world-local-dev", ".agents/skills/world-local-dev"}

// Source is where a template is taken from.
type Source struct {
	// Dir is a local template root: a World Engine checkout, or its pkg/template directory. The
	// template is copied from it, and the project builds against the checkout it is in. When Dir
	// is empty, the template is cloned from its repository at Ref.
	Dir string
	// Ref is the tag or branch a template is cloned at: the World Engine release this binary was
	// built from, or main for a build that is not a release (see version.WorldEngine).
	Ref string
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

// Scaffold creates a new project at targetDir from the given template: it clones
// and instantiates the template (see InstantiateTemplate) at the World Engine
// release this binary was built from, then tidies dependencies. It is the single entry point for
// callers that don't manage the individual steps (e.g. the editor). On any
// failure it leaves nothing behind — targetDir is removed so the name stays
// retryable.
func Scaffold(ctx context.Context, tmpl GameTemplate, targetDir string) error {
	if err := InstantiateTemplate(ctx, tmpl.URL, version.WorldEngine(), targetDir, tmpl.Subdir); err != nil {
		return err
	}

	if err := Tidy(ctx, targetDir); err != nil {
		// InstantiateTemplate created targetDir; drop it so a retry starts clean.
		removeAll(ctx, targetDir)
		return err
	}

	return nil
}

// InstantiateTemplate clones a git template and turns it into a ready-to-build
// project named after targetDir's base: it writes a go.mod, rewrites example
// imports to the module path, and sets world.toml's project field. On any failure
// the partially-created targetDir is removed so the name stays retryable. All
// paths are explicit — no [os.Chdir].
//
// The go.mod requires World Engine at the revision the template was cloned at: version itself
// when it is a release tag, and otherwise (a branch, such as main) the commit the clone checked
// out, so that the template and the module it builds against are one revision.
func InstantiateTemplate(ctx context.Context, url, version, targetDir, subdir string) error {
	_, err := Instantiate(ctx, GameTemplate{URL: url, Subdir: subdir}, Source{Ref: version}, targetDir)

	return err
}

// Instantiate turns tmpl, taken from src, into a ready-to-build project at targetDir, as
// InstantiateTemplate does, and says where the template came from.
//
// A template from a local template root (src.Dir) is copied from it, and the project's go.mod
// requires World Engine at v0.0.0 with a replace directive to the World Engine checkout the root
// is in: the template and the module are then one checkout, uncommitted changes included. A root
// that is not inside a World Engine checkout is refused.
func Instantiate(ctx context.Context, tmpl GameTemplate, src Source, targetDir string) (Origin, error) {
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Origin{}, eris.Errorf("Project named '%s' already exists in this directory, "+
				"please change the directory or use another name", targetDir)
		}

		return Origin{}, eris.Wrap(err, "failed to create project directory")
	}

	var (
		origin Origin
		err    error
	)

	if src.Dir != "" {
		origin, err = instantiateLocal(src.Dir, targetDir, tmpl.Subdir)
	} else {
		origin, err = instantiate(ctx, tmpl.URL, src.Ref, targetDir, tmpl.Subdir)
	}

	if err != nil {
		removeAll(ctx, targetDir)
		return Origin{}, err
	}

	return origin, nil
}

// removeAll removes path best-effort, logging (rather than silently discarding)
// any failure.
func removeAll(ctx context.Context, path string) {
	if err := os.RemoveAll(path); err != nil {
		slog.Default().WarnContext(ctx, "worldscaffold: failed to clean up directory after failure",
			"path", path, "err", err)
	}
}

// instantiate does the clone + project setup into targetDir. Instantiate owns the existence
// check and the failure cleanup.
func instantiate(ctx context.Context, url, version, targetDir, subdir string) (Origin, error) {
	// Clone to temp directory
	tempDir, err := os.MkdirTemp("", "world-cli-clone-*")
	if err != nil {
		return Origin{}, eris.Wrap(err, "failed to create temp directory")
	}
	defer removeAll(ctx, tempDir)

	// Clone with tag/branch fallback (git --branch resolves both tags and branches)
	cloneOpts := &gogit.CloneOptions{
		URL:           url,
		Depth:         1,
		SingleBranch:  true,
		ReferenceName: plumbing.NewTagReferenceName(version),
	}

	repo, err := gogit.PlainCloneContext(ctx, tempDir, false, cloneOpts)
	if err != nil {
		if eris.Is(err, plumbing.ErrReferenceNotFound) || errors.As(err, &gogit.NoMatchingRefSpecError{}) {
			cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(version)
			repo, err = gogit.PlainCloneContext(ctx, tempDir, false, cloneOpts)
		}
	}

	if err != nil {
		return Origin{}, eris.Wrapf(err, "failed to clone repository from %s", url)
	}

	head, err := repo.Head()
	if err != nil {
		return Origin{}, eris.Wrapf(err, "failed to read the commit cloned from %s", url)
	}

	origin := Origin{
		Template: url + " at " + version,
		Commit:   head.Hash().String(),
		Release:  semver.IsValid(version),
	}

	// A branch moves: the module is required at the commit the template came from, which go mod
	// tidy turns into that commit's version.
	required := version
	if !origin.Release {
		required = origin.Commit
	}

	// Determine source path
	srcPath := tempDir
	if subdir != "" {
		srcPath = filepath.Join(tempDir, subdir)
		if _, err := os.Stat(srcPath); errors.Is(err, fs.ErrNotExist) {
			return Origin{}, eris.Errorf("subdirectory '%s' not found in repository", subdir)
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

// localTemplateDir finds the template subdir names (pkg/template/<name>) under root, which is a
// World Engine checkout or its template root, and returns its absolute path.
func localTemplateDir(root, subdir string) (string, error) {
	name := path.Base(subdir)

	for _, dir := range []string{filepath.Join(root, filepath.FromSlash(subdir)), filepath.Join(root, name)} {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			abs, err := filepath.Abs(dir)
			if err != nil {
				return "", eris.Wrapf(err, "failed to resolve %s", dir)
			}

			return abs, nil
		}
	}

	return "", eris.Errorf("no template '%s' in %s: pass a World Engine checkout or its pkg/template directory",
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
			return "", eris.Errorf("%s is not inside a World Engine checkout: a local template builds against "+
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

// setupProject copies the template at srcPath into targetDir and makes it a project: a go.mod
// that requires World Engine at engineVersion (and replaces it with the checkout at engineDir,
// when there is one), the template's imports rewritten to the module, world.toml's project, and
// the agent skills. All paths are explicit, no chdir.
func setupProject(srcPath, targetDir, engineVersion, engineDir string) error {
	// Copy to target (using otiai10/copy with git artifact filtering)
	if err := copyTemplateDirectory(srcPath, targetDir); err != nil {
		return eris.Wrap(err, "failed to copy template")
	}

	// Setup Go module. The project name (world.toml + folder) is the target's base; the module
	// path used for import rewriting is whatever go.mod actually declares, so the two stay
	// consistent even if a template ever ships its own go.mod.
	projectName := filepath.Base(targetDir)
	if err := createGoModIn(targetDir, projectName, engineVersion); err != nil {
		return eris.Wrap(err, "failed to create go.mod")
	}

	if engineDir != "" {
		if err := replaceEngine(targetDir, engineDir); err != nil {
			return eris.Wrap(err, "failed to point go.mod at the World Engine checkout")
		}
	}

	if err := rewriteImportsIn(targetDir, moduleNameFromGoMod(targetDir, projectName)); err != nil {
		return eris.Wrap(err, "failed to rewrite imports")
	}

	// Set world.toml's project field to the folder name.
	if err := worldtoml.WriteProject(filepath.Join(targetDir, worldtoml.FileName), projectName); err != nil {
		return eris.Wrap(err, "failed to set project in world.toml")
	}

	return writeAgentSkills(targetDir)
}

// replaceEngine adds a replace directive to dir's go.mod that points World Engine at engineDir.
func replaceEngine(dir, engineDir string) error {
	goModPath := filepath.Join(dir, "go.mod")

	data, err := os.ReadFile(goModPath)
	if err != nil {
		return err
	}

	file, err := modfile.Parse(goModPath, data, nil)
	if err != nil {
		return err
	}

	if err := file.AddReplace(worldEngineModule, "", engineDir, ""); err != nil {
		return err
	}

	out, err := file.Format()
	if err != nil {
		return err
	}

	return os.WriteFile(goModPath, out, 0o600) // #nosec G703 -- the go.mod of the project being scaffolded
}

// Requirement is the World Engine a project's go.mod requires.
type Requirement struct {
	// Version is the required version.
	Version string
	// Replacement is the directory a replace directive points World Engine at, or "".
	Replacement string
}

// EngineRequirement reads the World Engine requirement of the project in dir: after Tidy, the
// version the project builds against. A version go.mod holds before tidy (a branch, a commit) is
// returned as written.
func EngineRequirement(dir string) (Requirement, error) {
	goModPath := filepath.Join(dir, "go.mod")

	data, err := os.ReadFile(goModPath)
	if err != nil {
		return Requirement{}, eris.Wrap(err, "failed to read go.mod")
	}

	// Before tidy a version may be a branch or a commit, which the parser takes only as a valid
	// version: it is given a placeholder, and World Engine's is reported as written.
	var written string

	file, err := modfile.Parse(goModPath, data, func(path, v string) (string, error) {
		if semver.IsValid(v) {
			return v, nil
		}

		if path == worldEngineModule {
			written = v
		}

		return localEngineVersion, nil
	})
	if err != nil {
		return Requirement{}, eris.Wrap(err, "failed to parse go.mod")
	}

	var req Requirement

	for _, r := range file.Require {
		if r.Mod.Path == worldEngineModule {
			req.Version = cmp.Or(written, r.Mod.Version)
		}
	}

	if req.Version == "" {
		return Requirement{}, eris.Errorf("%s does not require %s", goModPath, worldEngineModule)
	}

	for _, r := range file.Replace {
		if r.Old.Path == worldEngineModule && (r.Old.Version == "" || r.Old.Version == req.Version) {
			req.Replacement = r.New.Path
		}
	}

	return req, nil
}

// writeAgentSkills drops the local-dev skill into the project; a template that ships its own copy wins.
func writeAgentSkills(dir string) error {
	for _, rel := range skillDirs {
		path := filepath.Join(dir, filepath.FromSlash(rel), "SKILL.md")
		if _, err := os.Stat(path); err == nil {
			continue
		}

		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return eris.Wrapf(err, "failed to create %s", filepath.Dir(path))
		}

		if err := os.WriteFile(path, []byte(localDevSkill), 0o600); err != nil {
			return eris.Wrapf(err, "failed to write %s", path)
		}
	}

	return nil
}

// copyTemplateDirectory copies src to dst, skipping .git directories and .gitkeep files.
func copyTemplateDirectory(src, dst string) error {
	return copydir.Copy(src, dst, copydir.Options{
		Skip: skipGitArtifacts,
	})
}

// skipGitArtifacts returns true for .git directories and .gitkeep placeholder files.
func skipGitArtifacts(info os.FileInfo, src, _ string) (bool, error) {
	name := filepath.Base(src)

	// Skip .git directory
	if info.IsDir() && name == ".git" {
		return true, nil
	}

	// Skip .gitkeep placeholder files
	if !info.IsDir() && name == ".gitkeep" {
		return true, nil
	}

	return false, nil
}

// createGoModIn creates a go.mod in the specified directory if one doesn't exist, requiring World Engine
// at the version the template was cloned at. Without the requirement, go mod tidy resolves World Engine
// to its latest release, and after a breaking release that no longer compiles the cloned template.
//
// The go.mod also declares the World CLI as a Go tool. The CLI ships in the world-engine module, so
// `go tool world` always matches the World Engine release the project builds against.
func createGoModIn(dir, moduleName, worldEngineVersion string) error {
	goModPath := filepath.Join(dir, "go.mod")

	if _, err := os.Stat(goModPath); err == nil {
		return nil // already exists
	} else if !os.IsNotExist(err) {
		return eris.Wrap(err, "failed to check go.mod")
	}

	content := strings.NewReplacer(
		"{{MODULE_NAME}}", moduleName, "{{WORLD_ENGINE_VERSION}}", worldEngineVersion,
	).Replace(goModTemplate)
	// Use 0600 to satisfy gosec G306; go.mod is not sensitive, but stricter perms are acceptable.
	if err := os.WriteFile(goModPath, []byte(content), 0o600); err != nil {
		return eris.Wrap(err, "failed to write go.mod")
	}

	return nil
}

// moduleNameFromGoMod returns the module path declared in dir/go.mod, or fallback
// if it can't be read or parsed. This keeps import rewriting consistent with a
// go.mod the template may have shipped (createGoModIn leaves an existing one
// untouched); for the normal case (no go.mod) it equals fallback.
func moduleNameFromGoMod(dir, fallback string) string {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return fallback
	}

	if mod := modfile.ModulePath(data); mod != "" {
		return mod
	}

	return fallback
}

// rewriteImportsIn rewrites example imports in all .go files in the directory.
// It rewrites imports that reference github.com/argus-labs/world-engine/pkg/template/<template>/<rest>
// to <moduleName>/<rest>. Engine imports (the Cardinal framework's packages) are preserved.
//
// A rewritten file is formatted again, which sorts its import blocks: the module's name sorts
// elsewhere than the template's path did, and `world gen --check` compares a generated file byte
// for byte with what the generator writes.
func rewriteImportsIn(dir, moduleName string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return eris.Wrap(err, "failed to open project directory")
	}
	defer root.Close()

	re := regexp.MustCompile(`"` + regexp.QuoteMeta(worldEngineExamplePrefix) + `([^/]+)/([^"]+)"`)

	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if info.IsDir() {
			if info.Name() == ".git" {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		data, err := root.ReadFile(rel)
		if err != nil {
			return eris.Wrapf(err, "failed to read %s", path)
		}

		original := string(data)
		replaced := re.ReplaceAllStringFunc(original, func(m string) string {
			submatches := re.FindStringSubmatch(m)
			if len(submatches) != 3 {
				return m
			}
			// submatches[1] is <template>, submatches[2] is <rest>
			return fmt.Sprintf("\"%s/%s\"", moduleName, submatches[2])
		})

		if replaced == original {
			return nil
		}

		// A file gofmt cannot parse is the template's to fix; it is written as rewritten.
		out := []byte(replaced)
		if formatted, err := format.Source(out); err == nil {
			out = formatted
		}

		if err := root.WriteFile(rel, out, info.Mode()); err != nil {
			return eris.Wrapf(err, "failed to write %s", path)
		}

		return nil
	})
}

// Tidy runs go mod tidy in the specified project directory.
// Uses os/exec with explicit cmd.Dir — does not depend on or modify CWD.
func Tidy(ctx context.Context, projectDir string) error {
	select {
	case <-ctx.Done():
		return eris.Wrap(ctx.Err(), "context cancelled")
	default:
		// no-op
	}

	absDir, err := filepath.Abs(projectDir)
	if err != nil {
		return eris.Wrap(err, "failed to resolve project path")
	}

	out, err := goCommand(ctx, absDir, "mod", "tidy").CombinedOutput()
	if err == nil {
		return nil
	}

	// Check for world-engine module resolution issues. The retry gets World Engine at the version
	// go.mod requires, the revision the template was taken at; a replaced World Engine is not
	// fetched, so there is nothing to retry.
	outStr := string(out)
	req, reqErr := EngineRequirement(absDir)

	if reqErr == nil && req.Replacement == "" &&
		(strings.Contains(outStr, "module for package github.com/argus-labs/world-engine/") ||
			strings.Contains(outStr, cardinalPackage)) {
		worldEngineURL := cardinalPackage + "@" + req.Version
		// #nosec G204 -- the version the project's own go.mod requires
		if _, getErr := goCommand(ctx, absDir, "get", worldEngineURL).CombinedOutput(); getErr != nil {
			return prettifyGoToolError(outStr)
		}

		// Retry tidy
		if retryOut, retryErr := goCommand(ctx, absDir, "mod", "tidy").CombinedOutput(); retryErr != nil {
			return prettifyGoToolError(string(retryOut))
		}

		return nil
	}

	return prettifyGoToolError(outStr)
}

// goCommand builds a `go` invocation rooted at dir. dir is set explicitly, so
// this neither depends on nor modifies the process CWD.
func goCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	hideConsoleWindow(cmd)

	return cmd
}

func prettifyGoToolError(output string) error {
	// Private module via HTTPS without creds or through proxy/sumdb
	if strings.Contains(output, "terminal prompts disabled") ||
		strings.Contains(output, "sum.golang.org/lookup") ||
		(strings.Contains(output, "invalid version") && strings.Contains(output, "github.com/argus-labs/")) {
		return eris.New("go mod tidy failed: unable to fetch private module")
	}

	// Default: keep it concise (first line only)
	if idx := strings.IndexByte(output, '\n'); idx > 0 {
		output = output[:idx]
	}

	return eris.Errorf("go mod tidy failed: %s", output)
}
