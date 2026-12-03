package modfile

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Module is where the go command finds the module for a directory and the workspace it builds in.
type Module struct {
	// Root is the directory containing the module's go.mod.
	Root string
	// WorkFile is the active go.work file, or "" when the go command is not in workspace mode.
	WorkFile string
}

// FindModule resolves the Go module and active workspace for startDir using `go env GOMOD GOWORK`, so it
// honours GOWORK (including "off") and finds go.work the way the go command does. env is the environment
// for the go command; nil uses this process's environment.
func FindModule(startDir string, env []string) (Module, bool) {
	if startDir == "" {
		return Module{}, false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", "env", "GOMOD", "GOWORK")
	cmd.Dir = startDir

	if env != nil {
		// os/exec sets PWD to Dir only for a nil Env. Without it the go command reports symlink-resolved
		// paths, which no longer match paths built from startDir.
		abs, err := filepath.Abs(startDir)
		if err != nil {
			return Module{}, false
		}

		cmd.Env = append(slices.Clip(env), "PWD="+abs)
	}

	out, err := cmd.Output()
	if err != nil {
		return Module{}, false
	}

	lines := bufio.NewScanner(bytes.NewReader(out))
	modPath := nextLine(lines)
	workPath := nextLine(lines)

	if modPath == "" || modPath == "N/A" || modPath == "off" {
		return Module{}, false
	}

	if filepath.Clean(modPath) == filepath.Clean(os.DevNull) {
		return Module{}, false
	}

	if filepath.Base(modPath) != "go.mod" {
		return Module{}, false
	}

	if _, err := os.Stat(modPath); err != nil {
		return Module{}, false
	}

	mod := Module{Root: filepath.Dir(modPath)}
	if workPath != "" && workPath != "off" {
		mod.WorkFile = workPath
	}

	return mod, true
}

func nextLine(s *bufio.Scanner) string {
	if !s.Scan() {
		return ""
	}

	return strings.TrimSpace(s.Text())
}
