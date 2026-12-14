package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	gomod "golang.org/x/mod/modfile"

	"github.com/argus-labs/world-engine/cli/internal/modfile"
	"github.com/argus-labs/world-engine/cli/internal/version"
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
		if other, ok := workspacePinsOther(mod, running, env); ok {
			return other
		}
	}

	return pinsOther(f, running)
}

// workspacePinsOther reports whether the workspace in mod.WorkFile builds world-engine at a version other
// than running. Its second result is false when the workspace cannot be read or resolved, or does not
// include the module, since the go command then does not build the module in that workspace.
//
// A local world-engine (a workspace module, or a replace of every version) decides from the files alone.
// Otherwise it asks `go list -m` for the selected version, which a dependency of any workspace module can
// raise. Only `world` runs inside a workspace pay for that second go process.
func workspacePinsOther(mod modfile.Module, running string, env []string) (bool, bool) {
	data, err := os.ReadFile(mod.WorkFile)
	if err != nil {
		return false, false
	}

	work, err := gomod.ParseWork(mod.WorkFile, data, nil)
	if err != nil {
		return false, false
	}

	project, err := os.Stat(mod.Root)
	if err != nil {
		return false, false
	}

	workDir := filepath.Dir(mod.WorkFile)
	inWorkspace := false
	local := slices.ContainsFunc(work.Replace, replacesEngine(""))

	for _, use := range work.Use {
		root := use.Path
		if !filepath.IsAbs(root) {
			root = filepath.Join(workDir, root)
		}

		f, ok := parseGoMod(root)
		if !ok {
			continue
		}

		// #nosec G703 -- a workspace module directory the go command itself reads.
		if info, err := os.Stat(root); err == nil && os.SameFile(info, project) {
			inWorkspace = true
		}

		local = local || f.Module != nil && f.Module.Mod.Path == worldEngineModule ||
			slices.ContainsFunc(f.Replace, replacesEngine(""))
	}

	if !inWorkspace {
		return false, false
	}

	if local {
		return true, true
	}

	selected, ok := modfile.SelectModule(mod.Root, worldEngineModule, env)
	if !ok {
		return false, false
	}

	return selected.Main || selected.Replaced || selected.Version != running, true
}

// pinsOther reports whether go.mod f builds world-engine at a version other than running when the go
// command is not in workspace mode. Then the version f requires is the one the go command selects.
func pinsOther(f *gomod.File, running string) bool {
	required := ""

	for _, r := range f.Require {
		if r.Mod.Path == worldEngineModule {
			required = r.Mod.Version
		}
	}

	return slices.ContainsFunc(f.Replace, replacesEngine(required)) || required != running
}

// replacesEngine returns a predicate for a replace directive that applies to world-engine at version: one
// for that version or for every version. An empty version matches only replaces of every version.
func replacesEngine(version string) func(*gomod.Replace) bool {
	return func(r *gomod.Replace) bool {
		return r.Old.Path == worldEngineModule && (r.Old.Version == "" || r.Old.Version == version)
	}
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
