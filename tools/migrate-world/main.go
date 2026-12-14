// Command migrate-world updates World Go imports in a game checkout. Run world gen afterwards.
package main

import (
	"bytes"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	oldPath = "github.com/argus-labs/world-engine/pkg/world"
	newPath = "github.com/argus-labs/world-engine/world"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: migrate-world GAME_DIRECTORY")
		os.Exit(2)
	}

	if err := migrate(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func migrate(root string) error {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()

	return fs.WalkDir(dir.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() {
			name := entry.Name()
			if path != "." && (strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules") {
				return filepath.SkipDir
			}

			return nil
		}

		if !entry.Type().IsRegular() || filepath.Ext(path) != ".go" {
			return nil
		}

		return rewrite(dir, path)
	})
}

func rewrite(dir *os.Root, path string) error {
	data, err := dir.ReadFile(path)
	if err != nil {
		return err
	}

	if !bytes.Contains(data, []byte(oldPath)) {
		return nil
	}

	set := token.NewFileSet()

	file, err := parser.ParseFile(set, path, data, parser.ImportsOnly)
	if err != nil {
		return err
	}

	var out bytes.Buffer

	start := 0

	for _, spec := range file.Imports {
		value, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return err
		}

		if value != oldPath && !strings.HasPrefix(value, oldPath+"/") {
			continue
		}

		out.Write(data[start:set.PositionFor(spec.Path.Pos(), false).Offset])
		out.WriteString(strconv.Quote(newPath + strings.TrimPrefix(value, oldPath)))

		start = set.PositionFor(spec.Path.End(), false).Offset
	}

	if start == 0 {
		return nil
	}

	out.Write(data[start:])
	fmt.Fprintln(os.Stdout, path)

	return dir.WriteFile(path, out.Bytes(), 0o600)
}
