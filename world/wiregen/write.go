package wiregen

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Files is the set of outputs of one generation run. Combine the files of
// several shards to prepare their locks, codecs and client bindings together.
type Files []File

// Stale returns the paths that are missing or out of date.
func (files Files) Stale() []string {
	var paths []string

	for _, file := range files {
		if file.Stale {
			paths = append(paths, file.Path)
		}
	}

	return paths
}

// Write prepares every changed output before replacing any file. A reader
// always sees a complete file on systems with atomic rename. The set of
// renames is not a transaction. Retry after an interrupted publication.
func (files Files) Write() error {
	type replacement struct {
		file       *File
		temp, path string
	}

	var staged []replacement
	defer func() {
		for _, entry := range staged {
			if entry.temp != "" {
				_ = os.Remove(entry.temp)
			}
		}
	}()

	seen := make(map[string]bool, len(files))
	for i := range files {
		file := &files[i]

		path, mode, err := outputTarget(file)
		if err != nil {
			return fmt.Errorf("%w: prepare %s: %w", ErrSource, file.Path, err)
		}

		if seen[path] {
			return fmt.Errorf("%w: multiple outputs target %s", ErrSource, path)
		}

		seen[path] = true

		if !file.Stale {
			continue
		}

		out, err := os.CreateTemp(filepath.Dir(path), ".world-gen-*")
		if err != nil {
			return fmt.Errorf("%w: stage %s: %w", ErrSource, path, err)
		}

		staged = append(staged, replacement{file, out.Name(), path})
		if err := writeTemp(out, file.Content, mode); err != nil {
			return fmt.Errorf("%w: stage %s: %w", ErrSource, path, err)
		}
	}

	for i, entry := range staged {
		if err := os.Rename(entry.temp, entry.path); err != nil {
			return fmt.Errorf("%w: replace %s: %w", ErrSource, entry.path, err)
		}

		staged[i].temp = ""
		entry.file.Stale = false
	}

	return nil
}

func writeTemp(out *os.File, content []byte, mode os.FileMode) error {
	_, err := out.Write(content)
	if err == nil {
		err = out.Chmod(mode)
	}

	return errors.Join(err, out.Close())
}

// Preserve an existing binding's permissions and symlink. Resolving the
// directory also catches aliases when two outputs point at the same file.
func outputTarget(file *File) (string, os.FileMode, error) {
	path, err := filepath.Abs(file.Path)
	if err != nil {
		return "", 0, err
	}

	if !file.Stale {
		// Reserve current files too. A stale symlink must not replace an
		// up-to-date lock or binding that shares its destination.
		resolved, err := filepath.EvalSymlinks(path)
		return resolved, 0, err
	}

	dir := filepath.Dir(path)
	// #nosec G301 -- generated source directories are readable like the source tree.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}

	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		dir, err = filepath.EvalSymlinks(dir)
		return filepath.Join(dir, filepath.Base(path)), 0o644, err
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", 0, err
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return "", 0, err
	}

	if !info.Mode().IsRegular() || info.Mode().Perm()&0o222 == 0 {
		return "", 0, fmt.Errorf("%s is not a writable regular file", path)
	}

	return resolved, info.Mode().Perm(), nil
}
