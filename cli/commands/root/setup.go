package root

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/pkg/dnslabel"
	"github.com/argus-labs/world-engine/cli/pkg/version"
	"github.com/argus-labs/world-engine/cli/pkg/worldscaffold"
)

type SetupCmd struct {
	Directory   string `arg:"" type:"path"        help:"New directory, e.g. my-game"`
	Template    string `                          help:"basic (sample game), bare (empty module) or demo (two shards)" short:"t" default:"basic"`
	TemplateDir string `       type:"existingdir" help:"Use a World Engine checkout or its pkg/template directory"`
	JSON        bool   `                          help:"Print project and source details as JSON"                                                name:"json"`
}

type project struct {
	Directory   string `json:"directory"`
	Template    string `json:"template"`
	Source      string `json:"source"`
	Commit      string `json:"commit,omitempty"`
	Version     string `json:"version"`
	Replacement string `json:"replacement,omitempty"`
}

func (c *SetupCmd) Run(ctx context.Context) error {
	if !dnslabel.IsCanonical(filepath.Base(c.Directory)) {
		return errors.New(
			"use lowercase letters, digits and single hyphens for the project name (max 63 characters, e.g. my-game)",
		)
	}

	tmpl, err := worldscaffold.GetTemplateByName(c.Template)
	if err != nil {
		return err
	}

	telemetry.PosthogCaptureEvent(
		"setup-command",
		map[string]any{"template": tmpl.ShortName, "local_template": c.TemplateDir != ""},
	)

	origin, err := worldscaffold.Instantiate(
		ctx,
		*tmpl,
		worldscaffold.Source{Dir: c.TemplateDir, Ref: version.WorldEngine()},
		c.Directory,
	)
	if err != nil {
		return err
	}

	req, err := prepareProject(ctx, c.Directory)
	if err != nil {
		// Instantiate created this directory exclusively. Leave the name available for a retry.
		return errors.Join(err, os.RemoveAll(c.Directory))
	}

	p := project{c.Directory, tmpl.ShortName, origin.Template, origin.Commit, req.Version, req.Replacement}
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

	next := "world dev"
	if tmpl.ShortName == "demo" {
		next = "world start"
		if p.Replacement != "" {
			next = "world check  # Run go mod vendor before world start with this local checkout"
		}
	}

	fmt.Fprintf(os.Stdout, "\n\n  cd %q\n  %s\n", p.Directory, next)

	return nil
}

func prepareProject(ctx context.Context, dir string) (worldscaffold.Requirement, error) {
	if err := worldscaffold.Tidy(ctx, dir); err != nil {
		return worldscaffold.Requirement{}, err
	}

	return worldscaffold.EngineRequirement(dir)
}
