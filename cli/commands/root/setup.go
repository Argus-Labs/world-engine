package root

import (
	"github.com/argus-labs/world-engine/cli/commands/root/tui"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/internal/tui/kit/program"
)

type SetupCmd struct {
	Directory   string `arg:"" optional:"" type:"path"        help:"The directory to create the project in (name must be lowercase letters, numbers, and hyphens)"`
	Template    string `                                      help:"Template to use (skips interactive selection). Options: basic, demo, bare"                                                                           short:"t"`
	TemplateDir string `                   type:"existingdir" help:"Copy the template from a World Engine checkout (or its pkg/template directory) instead of cloning it. The project then builds against that checkout"           placeholder:"DIR"`
}

func (c *SetupCmd) Run() error {
	telemetry.PosthogCaptureEvent("setup-command", map[string]any{
		"directory":      c.Directory,
		"template":       c.Template,
		"local_template": c.TemplateDir != "",
	})

	p := program.NewTeaProgram(tui.NewWorldSetupModel(c.Directory, c.Template).WithTemplateDir(c.TemplateDir))
	if _, err := p.Run(); err != nil {
		return err
	}

	return nil
}
