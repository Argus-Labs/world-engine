package modfile

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// FindModuleRoot resolves the Go module root using `go env GOMOD`.
func FindModuleRoot(startDir string) (string, bool) {
	if startDir == "" {
		return "", false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", "env", "GOMOD")
	cmd.Dir = startDir

	modPathBytes, err := cmd.Output()
	if err != nil {
		return "", false
	}

	modPath := strings.TrimSpace(string(modPathBytes))
	if modPath == "" || modPath == "N/A" || modPath == "off" {
		return "", false
	}

	if filepath.Clean(modPath) == filepath.Clean(os.DevNull) {
		return "", false
	}

	if filepath.Base(modPath) != "go.mod" {
		return "", false
	}

	if _, err := os.Stat(modPath); err != nil {
		return "", false
	}

	return filepath.Dir(modPath), true
}
