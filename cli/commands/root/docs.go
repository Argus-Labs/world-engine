package root

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/pkg/browser"
	"github.com/rotisserie/eris"
	"golang.org/x/term"

	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

const docsURL = "https://world.dev"

type DocsCmd struct{}

func (c *DocsCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("docs-command", nil)

	confirmed := false

	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd())) {
		var err error

		confirmed, err = confirmPrompt(ctx, os.Stdin, os.Stdout, "Open "+docsURL+" in your browser?")
		if err != nil {
			return eris.Wrap(err, "failed to confirm")
		}
	}

	if !confirmed {
		printer.Notificationf("Please visit this URL to view the docs: %s", docsURL)
		printer.NewLine(1)

		return nil
	}

	if err := browser.OpenURL(docsURL); err != nil {
		return eris.Wrap(err, "failed to open browser")
	}

	return nil
}

func confirmPrompt(ctx context.Context, r io.Reader, w io.Writer, prompt string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	scanner := bufio.NewScanner(r)

	for {
		if _, err := fmt.Fprintf(w, "%s (y/n): ", prompt); err != nil {
			return false, err
		}

		scanned := make(chan bool, 1)

		go func() { scanned <- scanner.Scan() }()

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case ok := <-scanned:
			if !ok {
				if err := scanner.Err(); err != nil {
					return false, err
				}

				if _, err := fmt.Fprintln(w); err != nil {
					return false, err
				}

				return false, nil
			}
		}

		switch strings.ToLower(scanner.Text()) {
		case "", "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			if _, err := fmt.Fprintln(w, `Must be "y" or "n"`); err != nil {
				return false, err
			}
		}
	}
}
