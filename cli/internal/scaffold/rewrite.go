package scaffold

import (
	"fmt"
	"go/format"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	worldEngineExamplePrefix = "github.com/argus-labs/world-engine/templates/"
	legacyTemplatePrefix     = "github.com/argus-labs/world-engine/pkg/template/"
)

var templateImportRE = regexp.MustCompile(
	`"(?:` + regexp.QuoteMeta(worldEngineExamplePrefix) +
		`|` + regexp.QuoteMeta(legacyTemplatePrefix) +
		`)([^/]+)/([^"]+)"`,
)

// rewriteImportsIn rewrites example imports in all .go files in the directory.
// It rewrites imports that reference github.com/argus-labs/world-engine/templates/<template>/<rest>
// to <moduleName>/<rest>. Engine imports (the World framework's packages) are preserved.
//
// A rewritten file is formatted again, which sorts its import blocks: the module's name sorts
// elsewhere than the template's path did, and `world gen --check` compares a generated file byte
// for byte with what the generator writes.
func rewriteImportsIn(dir, moduleName string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("failed to open project directory: %w", err)
	}
	defer root.Close()

	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		return rewriteGoFile(root, dir, path, d, moduleName)
	})
}

func rewriteGoFile(root *os.Root, dir, path string, d fs.DirEntry, moduleName string) error {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return err
	}

	data, err := root.ReadFile(rel)
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", path, err)
	}

	original := string(data)
	replaced := templateImportRE.ReplaceAllStringFunc(original, func(m string) string {
		submatches := templateImportRE.FindStringSubmatch(m)
		if len(submatches) != 3 {
			return m
		}

		// submatches[1] is <template>, submatches[2] is <rest>
		return fmt.Sprintf("\"%s/%s\"", moduleName, submatches[2])
	})

	if replaced == original {
		return nil
	}

	// A file gofmt cannot parse is the template's to fix; it is written as rewritten.
	out := []byte(replaced)
	if formatted, err := format.Source(out); err == nil {
		out = formatted
	}

	info, err := d.Info()
	if err != nil {
		return fmt.Errorf("failed to stat %s: %w", path, err)
	}

	if err := root.WriteFile(rel, out, info.Mode()); err != nil {
		return fmt.Errorf("failed to write %s: %w", path, err)
	}

	return nil
}
