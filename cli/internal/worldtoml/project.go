package worldtoml

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ProjectDir finds the nearest world.toml without escaping a Go module,
// workspace or Git checkout. Standalone packages keep their own directory.
func ProjectDir(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", fmt.Errorf("resolve project directory: %w", err)
	}

	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("resolve project directory: %w", err)
	}

	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}

	for current := dir; ; current = filepath.Dir(current) {
		for _, name := range []string{FileName, "go.mod", "go.work", ".git"} {
			_, err = os.Lstat(filepath.Join(current, name))
			switch {
			case errors.Is(err, os.ErrNotExist):
				continue
			case err != nil:
				return "", fmt.Errorf("find %s: %w", FileName, err)
			case name == FileName:
				return current, nil
			default:
				return dir, nil
			}
		}

		if filepath.Dir(current) == current {
			return dir, nil
		}
	}
}
