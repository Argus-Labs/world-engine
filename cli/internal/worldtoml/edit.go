package worldtoml

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/rotisserie/eris"
)

// projectFieldRE matches a `project = ...` assignment line. [ \t] rather than \s
// keeps the match on one line.
var projectFieldRE = regexp.MustCompile(`(?m)^[ \t]*project[ \t]*=.*$`)

// SetProject replaces the first project assignment in a world.toml document,
// which the World Engine templates define at the top level. It edits the text so
// comments and layout survive; a typed round-trip would drop every comment. If no
// project line exists the content is returned unchanged, and callers should
// validate afterwards (see WriteProject).
func SetProject(content, project string) string {
	match := projectFieldRE.FindStringIndex(content)
	if match == nil {
		return content
	}

	return content[:match[0]] + fmt.Sprintf("project = %q", project) + content[match[1]:]
}

// WriteProject reads the world.toml at path, sets its project field to project,
// validates the result, and writes it back. It fails without writing if the file
// is missing or the edit yields an invalid world.toml (e.g. there was no project
// line to set).
func WriteProject(path, project string) error {
	return edit(path, func(content string) string { return SetProject(content, project) })
}

// AddClients appends the selected binding destinations to a new project. A
// template that already owns [clients] fails validation before anything is written.
func AddClients(dir string, clients Clients) error {
	var section strings.Builder
	if err := toml.NewEncoder(&section).Encode(map[string]Clients{"clients": clients}); err != nil {
		return eris.Wrap(err, "encode client settings")
	}

	return edit(filepath.Join(dir, FileName), func(content string) string {
		return strings.TrimRight(content, "\r\n") + "\n\n" + section.String()
	})
}

func edit(path string, update func(string) string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return eris.Wrap(err, "failed to open project directory")
	}
	defer root.Close()

	name := filepath.Base(path)

	data, err := root.ReadFile(name)
	if err != nil {
		return eris.Wrap(err, "failed to read world.toml")
	}

	updated := update(string(data))

	if _, err := Load(strings.NewReader(updated)); err != nil {
		return eris.Wrap(err, "world.toml is invalid after editing")
	}

	// 0600 satisfies gosec G306; world.toml is not sensitive, but stricter perms
	// are acceptable.
	if err := root.WriteFile(name, []byte(updated), 0o600); err != nil {
		return eris.Wrap(err, "failed to write world.toml")
	}

	return nil
}
