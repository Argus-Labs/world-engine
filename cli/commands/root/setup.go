package root

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/argus-labs/world-engine/cli/internal/dnslabel"
	"github.com/argus-labs/world-engine/cli/internal/generate"
	"github.com/argus-labs/world-engine/cli/internal/scaffold"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/internal/version"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

type SetupCmd struct {
	Directory   string   `arg:"" type:"path"        help:"New directory, e.g. my-game"`
	Template    string   `                          help:"basic (sample game), bare (empty module) or demo (two shards)"                                                      short:"t" default:"basic"`
	TemplateDir string   `       type:"existingdir" help:"Use a specific World Engine checkout or templates directory"                                                                                  placeholder:"DIR"`
	Clients     []string `                          help:"Generate bindings under client/ and save the paths in world.toml (typescript, csharp or both separated by a comma)"                           placeholder:"LANG" name:"client" optional:"" enum:"typescript,csharp"`
	JSON        bool     `                          help:"Print project and source details as JSON"                                                                                                                        name:"json"`
}

type project struct {
	Directory   string            `json:"directory"`
	Template    string            `json:"template"`
	Source      string            `json:"source"`
	Commit      string            `json:"commit,omitempty"`
	Version     string            `json:"version"`
	Replacement string            `json:"replacement,omitempty"`
	Clients     worldtoml.Clients `json:"clients,omitzero"`
}

func (c *SetupCmd) Run(ctx context.Context) error {
	if !dnslabel.IsCanonical(filepath.Base(c.Directory)) {
		return errors.New(
			"use lowercase letters, digits and single hyphens for the project name (max 63 characters, e.g. my-game)",
		)
	}

	tmpl, err := scaffold.GetTemplateByName(c.Template)
	if err != nil {
		return err
	}

	source := scaffold.SetupSource(c.TemplateDir, version.WorldEngine())
	telemetry.PosthogCaptureEvent(
		"setup-command",
		map[string]any{"template": tmpl.ShortName, "local_template": source.Dir != ""},
	)

	origin, err := scaffold.Instantiate(ctx, *tmpl, source, c.Directory)
	if err != nil {
		return err
	}

	var clients worldtoml.Clients

	for _, lang := range c.Clients {
		switch lang {
		case "typescript":
			clients.TypeScript = "client/typescript/generated"
		case "csharp":
			clients.CSharp = "client/csharp/generated"
		}
	}

	req, err := prepareProject(ctx, c.Directory, clients)
	if err != nil {
		// Instantiate created this directory exclusively. Leave the name available for a retry.
		return errors.Join(err, os.RemoveAll(c.Directory))
	}

	p := project{
		Directory: c.Directory, Template: tmpl.ShortName, Source: origin.Template, Commit: origin.Commit,
		Version: req.Version, Replacement: req.Replacement, Clients: clients,
	}
	if c.JSON {
		return json.NewEncoder(os.Stdout).Encode(p)
	}

	fmt.Fprintf(
		os.Stdout,
		"Created %s (%s)\nTemplate: %s %s\nWorld Engine: %s",
		p.Directory,
		p.Template,
		p.Source,
		p.Commit[:min(12, len(p.Commit))],
		p.Version,
	)

	if p.Replacement != "" {
		fmt.Fprint(os.Stdout, " => ", p.Replacement, " (local checkout, including uncommitted changes)")
	}

	if p.Clients.TypeScript != "" {
		fmt.Fprint(os.Stdout, "\nTypeScript bindings: ", p.Clients.TypeScript)
	}

	if p.Clients.CSharp != "" {
		fmt.Fprint(os.Stdout, "\nC# bindings: ", p.Clients.CSharp)
	}

	next := "dev --watch"
	if tmpl.ShortName == "demo" {
		next = "start"
	}

	fmt.Fprintf(os.Stdout, "\n\n  cd %q\n  go tool world %s\n", p.Directory, next)

	return nil
}

func prepareProject(ctx context.Context, dir string, clients worldtoml.Clients) (scaffold.Requirement, error) {
	if err := scaffold.Tidy(ctx, dir); err != nil {
		return scaffold.Requirement{}, err
	}

	if clients != (worldtoml.Clients{}) {
		if err := worldtoml.AddClients(dir, clients); err != nil {
			return scaffold.Requirement{}, err
		}

		if _, err := generate.Run(ctx, generate.Options{Dir: dir}); err != nil {
			return scaffold.Requirement{}, fmt.Errorf("generate client bindings: %w", err)
		}
	}

	return scaffold.EngineRequirement(dir)
}
