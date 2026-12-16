// Package scaffold creates World projects from local or remote templates.
package scaffold

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	copydir "github.com/otiai10/copy"

	"github.com/argus-labs/world-engine/cli/internal/logger"
	"github.com/argus-labs/world-engine/cli/internal/version"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// worldEngineModule is the module the templates are part of, and every project requires.
const worldEngineModule = "github.com/argus-labs/world-engine"

// localEngineVersion is the World Engine version a project scaffolded from a local template
// requires. A replace directive points the module at the checkout, so the version names nothing.
const localEngineVersion = "v0.0.0"

// localDevSkill is written into every new project so coding agents know the world CLI.
//
//go:embed templates/skills/world-local-dev/SKILL.md
var localDevSkill string

// Create installs the template for this binary's World Engine release and
// tidies the project's dependencies. It removes partial output on failure.
// Use [Instantiate] to choose a source or edit dependencies before [Tidy].
func Create(ctx context.Context, tmpl GameTemplate, targetDir string) error {
	if _, err := Instantiate(ctx, tmpl, SetupSource("", version.WorldEngine()), targetDir); err != nil {
		return err
	}

	if err := Tidy(ctx, targetDir); err != nil {
		// Instantiate created targetDir; drop it so a retry starts clean.
		removeAll(ctx, targetDir)
		return err
	}

	return nil
}

// Instantiate creates a project named after targetDir's base and returns its origin.
// It rewrites imports, go.mod and world.toml and removes partial output on failure.
// For git sources the module pins the release tag or the commit resolved from src.Ref.
// Call Tidy after any further changes to the project dependencies.
//
// A template from a local template root (src.Dir) is copied from it, and the project's go.mod
// requires World Engine at v0.0.0 with a replace directive to the World Engine checkout the root
// is in: the template and the module are then one checkout, uncommitted changes included. A root
// that is not inside a World Engine checkout is refused.
func Instantiate(ctx context.Context, tmpl GameTemplate, src Source, targetDir string) (Origin, error) {
	// #nosec G301 -- project directory should be readable/traversable per user umask.
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Origin{}, fmt.Errorf("project named '%s' already exists in this directory, "+
				"please change the directory or use another name", targetDir)
		}

		return Origin{}, fmt.Errorf("failed to create project directory: %w", err)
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
		logger.Slog().WarnContext(ctx, "scaffold: failed to clean up directory after failure",
			"path", path, "err", err)
	}
}

// setupProject copies the template at srcPath into targetDir and makes it a project: a go.mod
// that requires World Engine at engineVersion (and replaces it with the checkout at engineDir,
// when there is one), the template's imports rewritten to the module, world.toml's project, and
// the agent skills. All paths are explicit, no chdir.
func setupProject(srcPath, targetDir, engineVersion, engineDir string) error {
	// Copy to target (using otiai10/copy with git artifact filtering)
	if err := copyTemplateDirectory(srcPath, targetDir); err != nil {
		return fmt.Errorf("failed to copy template: %w", err)
	}

	// Setup Go module. The project name (world.toml + folder) is the target's base; the module
	// path used for import rewriting is whatever go.mod actually declares, so the two stay
	// consistent even if a template ever ships its own go.mod.
	projectName := filepath.Base(targetDir)
	if err := createGoModIn(targetDir, projectName, engineVersion); err != nil {
		return fmt.Errorf("failed to create go.mod: %w", err)
	}

	if engineDir != "" {
		if err := replaceEngine(targetDir, engineDir); err != nil {
			return fmt.Errorf("failed to point go.mod at the World Engine checkout: %w", err)
		}
	}

	if err := rewriteImportsIn(targetDir, moduleNameFromGoMod(targetDir, projectName)); err != nil {
		return fmt.Errorf("failed to rewrite imports: %w", err)
	}

	// Set world.toml's project field to the folder name.
	if err := worldtoml.WriteProject(filepath.Join(targetDir, worldtoml.FileName), projectName); err != nil {
		return fmt.Errorf("failed to set project in world.toml: %w", err)
	}

	return writeAgentSkills(targetDir)
}

// writeAgentSkills drops the local-dev skill into the project; a template that ships its own copy wins.
func writeAgentSkills(dir string) error {
	// Per-agent skill locations: Claude Code and the .agents convention (Codex).
	skillDirs := []string{".claude/skills/world-local-dev", ".agents/skills/world-local-dev"}

	for _, rel := range skillDirs {
		path := filepath.Join(dir, filepath.FromSlash(rel), "SKILL.md")
		if _, err := os.Stat(path); err == nil {
			continue
		}

		// #nosec G301 -- project skill directory should respect user umask.
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("failed to create %s: %w", filepath.Dir(path), err)
		}

		if err := os.WriteFile(path, []byte(localDevSkill), 0o600); err != nil {
			return fmt.Errorf("failed to write %s: %w", path, err)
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
