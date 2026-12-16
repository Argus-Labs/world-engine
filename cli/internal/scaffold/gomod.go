package scaffold

import (
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

//go:embed templates/go_mod_template
var goModTemplate string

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
		return Requirement{}, fmt.Errorf("failed to read go.mod: %w", err)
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
		return Requirement{}, fmt.Errorf("failed to parse go.mod: %w", err)
	}

	var req Requirement

	for _, r := range file.Require {
		if r.Mod.Path == worldEngineModule {
			req.Version = cmp.Or(written, r.Mod.Version)
		}
	}

	if req.Version == "" {
		return Requirement{}, fmt.Errorf("%s does not require %s", goModPath, worldEngineModule)
	}

	for _, r := range file.Replace {
		if r.Old.Path == worldEngineModule && (r.Old.Version == "" || r.Old.Version == req.Version) {
			req.Replacement = r.New.Path
		}
	}

	return req, nil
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
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to check go.mod: %w", err)
	}

	content := strings.NewReplacer(
		"{{MODULE_NAME}}", moduleName, "{{WORLD_ENGINE_VERSION}}", worldEngineVersion,
	).Replace(goModTemplate)
	// Use 0600 to satisfy gosec G306; go.mod is not sensitive, but stricter perms are acceptable.
	if err := os.WriteFile(goModPath, []byte(content), 0o600); err != nil {
		return fmt.Errorf("failed to write go.mod: %w", err)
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
