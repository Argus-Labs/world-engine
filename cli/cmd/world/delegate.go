package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	gomod "golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"

	"github.com/argus-labs/world-engine/cli/pkg/modfile"
	"github.com/argus-labs/world-engine/cli/pkg/version"
)

const (
	worldEngineModule = "github.com/argus-labs/world-engine"
	worldTool         = "github.com/argus-labs/world-engine/cli/cmd/world"

	// envDelegated marks a process started by a hand-off, so it runs the command instead of handing off again.
	envDelegated = "WORLD_CLI_DELEGATED"
)

// delegateToProjectTool hands the command to `go tool world` when the working directory is in a project
// that pins a different World CLI than this binary. A globally installed `world` is only an entry point:
// the CLI ships in the world-engine module, so a project pins its CLI through its World Engine version.
// It returns when this binary should run the command itself.
func delegateToProjectTool(args []string) {
	if os.Getenv(envDelegated) != "" {
		return
	}

	dir, err := os.Getwd()
	if err != nil || !projectPinsOtherCLI(dir, version.WorldEngine(), os.Environ()) {
		return
	}

	goBin, err := exec.LookPath("go")
	if err != nil {
		return
	}

	runGoTool(goBin, append([]string{"go", "tool", "world"}, args...), append(os.Environ(), envDelegated+"=1"))
}

// projectPinsOtherCLI reports whether the Go module containing dir declares the world tool at a World
// Engine other than running, as the go command run with env would resolve it. Inside a go.work workspace
// that is the workspace's world-engine. A replaced world-engine counts as other: its effective version is
// unknown.
func projectPinsOtherCLI(dir, running string, env []string) bool {
	mod, ok := modfile.FindModule(dir, env)
	if !ok {
		return false
	}

	f, ok := parseGoMod(mod.Root)
	if !ok || !slices.ContainsFunc(f.Tool, func(t *gomod.Tool) bool { return t.Path == worldTool }) {
		return false
	}

	if mod.WorkFile != "" {
		if other, ok := workspacePinsOther(mod, running); ok {
			return other
		}
	}

	return pinsOther(f, running)
}

// workspacePinsOther reports whether the workspace in mod.WorkFile builds world-engine at a version other
// than running. Its second result is false when the workspace cannot be read or does not include the
// module, since the go command then does not build the module in that workspace.
//
// It reads the files rather than asking `go list -m`, which would add a second go process to every
// `world` run in a workspace and can download modules when the module graph is not cached.
func workspacePinsOther(mod modfile.Module, running string) (bool, bool) {
	data, err := os.ReadFile(mod.WorkFile)
	if err != nil {
		return false, false
	}

	work, err := gomod.ParseWork(mod.WorkFile, data, nil)
	if err != nil {
		return false, false
	}

	workDir := filepath.Dir(mod.WorkFile)
	members := make([]*gomod.File, 0, len(work.Use))
	inWorkspace := false

	for _, use := range work.Use {
		root := use.Path
		if !filepath.IsAbs(root) {
			root = filepath.Join(workDir, root)
		}

		f, ok := parseGoMod(root)
		if !ok {
			continue
		}

		inWorkspace = inWorkspace || filepath.Clean(root) == filepath.Clean(mod.Root)

		members = append(members, f)
	}

	if !inWorkspace {
		return false, false
	}

	if slices.ContainsFunc(work.Replace, func(r *gomod.Replace) bool { return r.Old.Path == worldEngineModule }) {
		return true, true
	}

	// The workspace selects the highest world-engine its modules require, unless one of them is
	// world-engine itself or replaces it.
	selected := ""

	for _, f := range members {
		if f.Module != nil && f.Module.Mod.Path == worldEngineModule {
			return true, true
		}

		if slices.ContainsFunc(f.Replace, func(r *gomod.Replace) bool { return r.Old.Path == worldEngineModule }) {
			return true, true
		}

		for _, r := range f.Require {
			if r.Mod.Path == worldEngineModule && semver.Compare(r.Mod.Version, selected) > 0 {
				selected = r.Mod.Version
			}
		}
	}

	return selected != running, true
}

// pinsOther reports whether go.mod f, outside a workspace, builds world-engine at a version other than
// running.
func pinsOther(f *gomod.File, running string) bool {
	if slices.ContainsFunc(f.Replace, func(r *gomod.Replace) bool { return r.Old.Path == worldEngineModule }) {
		return true
	}

	return !slices.ContainsFunc(f.Require, func(r *gomod.Require) bool {
		return r.Mod.Path == worldEngineModule && r.Mod.Version == running
	})
}

// parseGoMod parses the go.mod in the module root dir.
func parseGoMod(dir string) (*gomod.File, bool) {
	path := filepath.Join(dir, "go.mod")

	data, err := os.ReadFile(path) // #nosec G703 -- a go.mod the go command itself reads for this project
	if err != nil {
		return nil, false
	}

	f, err := gomod.Parse(path, data, nil)
	if err != nil {
		return nil, false
	}

	return f, true
}
