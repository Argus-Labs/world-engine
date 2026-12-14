package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/goccy/go-json"
)

const goCommandTimeout = 30 * time.Second

// goModule is where the go command finds the module for a directory and the workspace it builds in.
type goModule struct {
	// Root is the directory containing the module's go.mod.
	Root string
	// WorkFile is the active go.work file, or "" when the go command is not in workspace mode.
	WorkFile string
}

// selectedModule is the version of a module that the go command builds.
type selectedModule struct {
	// Version is the selected version. It is empty for a workspace module.
	Version string
	// Replaced reports whether a replace directive substitutes the selected version.
	Replaced bool
	// Main reports whether the module is a workspace module rather than a dependency.
	Main bool
}

// findModule resolves the Go module and active workspace for startDir using `go env GOMOD GOWORK`, so it
// honours GOWORK (including "off") and finds go.work the way the go command does. env is the environment
// for the go command; nil uses this process's environment.
func findModule(startDir string, env []string) (goModule, bool) {
	if startDir == "" {
		return goModule{}, false
	}

	out, err := goOutput(startDir, env, "env", "GOMOD", "GOWORK")
	if err != nil {
		return goModule{}, false
	}

	modPath, workPath, _ := strings.Cut(string(out), "\n")
	modPath = strings.TrimSpace(modPath)
	workPath = strings.TrimSpace(workPath)

	if modPath == "" || modPath == "N/A" || modPath == "off" {
		return goModule{}, false
	}

	if filepath.Clean(modPath) == filepath.Clean(os.DevNull) {
		return goModule{}, false
	}

	if filepath.Base(modPath) != "go.mod" {
		return goModule{}, false
	}

	if _, err := os.Stat(modPath); err != nil {
		return goModule{}, false
	}

	mod := goModule{Root: filepath.Dir(modPath)}
	if workPath != "" && workPath != "off" {
		mod.WorkFile = workPath
	}

	return mod, true
}

// selectModule reports the version of module path that the go command selects when building in dir, using
// `go list -m`. It loads the module graph, so it costs more than findModule and can download go.mod files
// missing from the module cache. env is as for findModule.
func selectModule(dir, path string, env []string) (selectedModule, bool) {
	out, err := goOutput(dir, env, "list", "-m", "-json", path)
	if err != nil {
		return selectedModule{}, false
	}

	var m struct {
		Version string
		Main    bool
		Replace *struct{}
	}
	if err := json.Unmarshal(out, &m); err != nil {
		return selectedModule{}, false
	}

	return selectedModule{Version: m.Version, Replaced: m.Replace != nil, Main: m.Main}, true
}

// goOutput runs the go command in dir with env (nil for this process's environment) and returns its
// standard output.
func goOutput(dir string, env []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), goCommandTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir

	if env != nil {
		// os/exec sets PWD to Dir only for a nil Env. Without it the go command reports symlink-resolved
		// paths, which no longer match paths built from dir.
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}

		cmd.Env = append(slices.Clip(env), "PWD="+abs)
	}

	return cmd.Output()
}
