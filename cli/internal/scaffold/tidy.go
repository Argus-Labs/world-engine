package scaffold

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// worldPackage is the import path of the World framework every template is built on. Tidy
// names it to `go get` when the module cannot be resolved.
const worldPackage = "github.com/argus-labs/world-engine/world"

// Tidy runs go mod tidy in the specified project directory.
// Uses os/exec with explicit cmd.Dir — does not depend on or modify CWD.
func Tidy(ctx context.Context, projectDir string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context cancelled: %w", err)
	}

	absDir, err := filepath.Abs(projectDir)
	if err != nil {
		return fmt.Errorf("failed to resolve project path: %w", err)
	}

	out, err := goCommand(ctx, absDir, "mod", "tidy").CombinedOutput()
	if err == nil {
		return nil
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Check for world-engine module resolution issues. The retry gets World Engine at the version
	// go.mod requires, the revision the template was taken at; a replaced World Engine is not
	// fetched, so there is nothing to retry.
	outStr := string(out)

	req, reqErr := EngineRequirement(absDir)
	if reqErr != nil || req.Replacement != "" || !isWorldEngineResolutionErr(outStr) {
		return prettifyGoToolError(outStr)
	}

	worldEngineURL := worldPackage + "@" + req.Version
	// #nosec G204 -- the version the project's own go.mod requires
	if _, getErr := goCommand(ctx, absDir, "get", worldEngineURL).CombinedOutput(); getErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return prettifyGoToolError(outStr)
	}

	// Retry tidy
	if retryOut, retryErr := goCommand(ctx, absDir, "mod", "tidy").CombinedOutput(); retryErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return prettifyGoToolError(string(retryOut))
	}

	return nil
}

func isWorldEngineResolutionErr(output string) bool {
	return strings.Contains(output, "module for package github.com/argus-labs/world-engine/") ||
		strings.Contains(output, worldPackage)
}

// goCommand builds a `go` invocation rooted at dir. dir is set explicitly, so
// this neither depends on nor modifies the process CWD.
func goCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	hideConsoleWindow(cmd)

	return cmd
}

func prettifyGoToolError(output string) error {
	// Private module via HTTPS without creds or through proxy/sumdb
	if strings.Contains(output, "terminal prompts disabled") ||
		strings.Contains(output, "sum.golang.org/lookup") ||
		(strings.Contains(output, "invalid version") && strings.Contains(output, "github.com/argus-labs/")) {
		return errors.New("go mod tidy failed: unable to fetch private module")
	}

	// Default: keep it concise (first line only)
	if idx := strings.IndexByte(output, '\n'); idx > 0 {
		output = output[:idx]
	}

	return fmt.Errorf("go mod tidy failed: %s", output)
}
