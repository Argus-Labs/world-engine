package logtail

import (
	"context"
	"errors"
	"fmt"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/status"
	"github.com/argus-labs/world-engine/cli/internal/tui/kit/program"
)

// HistoryLines is the default history replay count on initial connect
// (Docker caps a tail at what the container's log driver keeps).
const HistoryLines = 200

// StreamFn opens one log stream into out; out is closed by the streamer
// when the stream ends. Returns when the stream terminates or ctx is canceled.
type StreamFn func(ctx context.Context, out chan<- status.LogLine) error

// Run runs the interactive tail view against any streamer (shard logs, platform logs, ...).
// Returns when the user presses ENTER or ctx is canceled. On 'r' (reload) or
// ctrl+r (purge & reload), invokes onReload then re-opens the stream; reload
// errors are printed, not returned — a failed reload shouldn't end the tail
// session. onReload nil hides and disables reload hotkeys. extras are the
// view's in-place actions, offered behind its legend toggle.
func Run(
	ctx context.Context,
	openStream StreamFn,
	onReload func(ctx context.Context, purge bool) error,
	extras []ExtraAction,
) error {
	if openStream == nil {
		return errors.New("openStream cannot be nil")
	}

	for {
		out, err := runOnce(ctx, openStream, onReload != nil, extras)
		if err != nil {
			return err
		}

		switch {
		case out.canceled:
			return context.Canceled
		case out.reload:
			if err := handleReload(ctx, onReload, out.purge); err != nil {
				return err
			}
			// loop reopens the log stream against any new container
		default:
			return nil
		}
	}
}

func runOnce(
	ctx context.Context,
	openStream StreamFn,
	canReload bool,
	extras []ExtraAction,
) (*model, error) {
	tailCtx, cancel := context.WithCancel(ctx)
	linesCh := make(chan status.LogLine, 256)
	streamErrCh := make(chan error, 1)

	go func() {
		streamErrCh <- openStream(tailCtx, linesCh)
	}()

	m := newModel(tailCtx, canReload, extras)
	prog := program.NewTeaProgram(m, tea.WithContext(ctx))
	pumpDone := make(chan struct{})

	go func() {
		defer close(pumpDone)

		pumpLogLines(prog, linesCh, streamErrCh)
	}()

	final, runErr := prog.Run()

	// Cancel the stream and wait for the pump goroutine to exit before returning
	// (and before any reload opens a new stream).
	cancel()
	<-pumpDone

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if runErr != nil {
		return nil, fmt.Errorf("run log tail view: %w", runErr)
	}

	out, ok := final.(*model)
	if !ok {
		return nil, errors.New("failed to cast tail model")
	}

	return out, nil
}

func handleReload(ctx context.Context, onReload func(ctx context.Context, purge bool) error, purge bool) error {
	rerr := onReload(ctx, purge)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if rerr != nil {
		if clierr.ShouldPrint(rerr) {
			printer.Errorf("Reload failed: %v\n", rerr)
		}

		return nil
	}

	printer.Infoln("✓ Reload complete — resuming tail")

	return nil
}

// pumpLogLines forwards lines from a StreamFn's output channel into prog
// until the stream closes it, then delivers the stream's terminal error.
// Program.Send becomes a no-op once the Program has exited, so pumpLogLines
// drains promptly once tailCtx is canceled and openStream closes linesCh.
func pumpLogLines(prog *tea.Program, linesCh <-chan status.LogLine, streamErrCh <-chan error) {
	for line := range linesCh {
		prog.Send(logLineMsg(line))
	}

	prog.Send(streamEndedMsg{Err: <-streamErrCh})
}
