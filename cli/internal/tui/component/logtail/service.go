package logtail

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/rotisserie/eris"

	errorspkg "github.com/argus-labs/world-engine/cli/internal/errors"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/tui/kit/program"
	"github.com/argus-labs/world-engine/cli/pkg/worldstatus"
)

// HistoryLines is the default history replay count on initial connect
// (Docker caps a tail at what the container's log driver keeps).
const HistoryLines = 200

// StreamFn opens one log stream into out; out is closed by the streamer
// when the stream ends. Returns when the stream terminates or ctx is canceled.
type StreamFn func(ctx context.Context, out chan<- worldstatus.LogLine) error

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
		return eris.New("openStream cannot be nil")
	}

	for {
		tailCtx, cancel := context.WithCancel(ctx)

		linesCh := make(chan worldstatus.LogLine, 256)

		streamErrCh := make(chan error, 1)
		go func() {
			streamErrCh <- openStream(tailCtx, linesCh)
		}()

		m := newModel(ctx, onReload != nil, extras)

		prog := program.NewTeaProgram(m, tea.WithContext(ctx))
		go pumpLogLines(prog, linesCh, streamErrCh)

		final, runErr := prog.Run()

		cancel() // stop this attempt's stream regardless of why we're here

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if runErr != nil {
			return eris.Wrap(runErr, "run log tail view")
		}

		out, ok := final.(*model)
		if !ok {
			return eris.New("failed to cast tail model")
		}

		switch {
		case out.canceled:
			return context.Canceled
		case out.reload:
			rerr := onReload(ctx, out.purge)
			if ctx.Err() != nil {
				return ctx.Err()
			}

			if rerr != nil {
				if errorspkg.ShouldPrint(rerr) {
					printer.Errorf("Reload failed: %v\n", rerr)
				}
			} else {
				printer.Infoln("✓ Reload complete — resuming tail")
			}
			// loop reopens the log stream against any new container
		default:
			return nil
		}
	}
}

// pumpLogLines forwards lines from a StreamFn's output channel into prog
// until the stream closes it, then delivers the stream's terminal error.
// Safe to keep running past prog.Run() returning: Program.Send becomes a
// no-op once the Program has exited.
func pumpLogLines(prog *tea.Program, linesCh <-chan worldstatus.LogLine, streamErrCh <-chan error) {
	for line := range linesCh {
		prog.Send(logLineMsg(line))
	}

	prog.Send(streamEndedMsg{Err: <-streamErrCh})
}
