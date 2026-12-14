package root

import (
	"github.com/pkg/browser"

	"github.com/argus-labs/world-engine/cli/internal/printer"
)

type DocsCmd struct {
	Open bool `help:"Open the docs in a browser"`
}

func (c *DocsCmd) Run() error {
	const url = "https://world.dev"
	printer.Infoln(url)

	if c.Open {
		return browser.OpenURL(url)
	}

	return nil
}
