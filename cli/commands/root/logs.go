package root

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"

	"github.com/charmbracelet/bubbles/key"
	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	errorspkg "github.com/argus-labs/world-engine/cli/internal/errors"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/internal/tui/component/logtail"
	"github.com/argus-labs/world-engine/cli/internal/tui/component/phasebox"
	tablepageselect "github.com/argus-labs/world-engine/cli/internal/tui/component/table_page_select"
	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	"github.com/argus-labs/world-engine/cli/pkg/local"
	"github.com/argus-labs/world-engine/cli/pkg/worldstatus"
)

// LogsCmd opens the picker only on an interactive terminal without a query.
type LogsCmd struct {
	Instance string `arg:"" optional:"" help:"Shard instance or platform container (default: all shards)"`
	Tail     int32  `                   help:"Lines per container (default 100, max 2000)"`
	Follow   bool   `                   help:"Keep streaming after the tail"                              short:"f"`
	JSON     bool   `                   help:"Write one JSON object per line"                                       name:"json"`
	Debug    bool   `                   help:"Enable debug mode"                                                                default:"true" negatable:""`
}

func (c *LogsCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("logs-world-command", nil)

	// A snapshot can read a stopped container. Only the interactive picker needs
	// a running platform for its reload and debug actions.
	picker := !c.JSON && !c.Follow && c.Instance == "" && c.Tail == 0 && progressForTerminal() == phasebox.TTY
	opts := worldRuntimeOpts{debug: c.Debug, requireRunning: picker}

	return withWorldRuntime(ctx, opts, func(rt *local.Runtime, cfg *service.Config, dockerClient *docker.Client) error {
		if !picker {
			return c.stream(ctx, rt)
		}

		err := runLogSelectionEntry(ctx, rt, cfg, dockerClient)
		if ctx.Err() != nil {
			return errorspkg.NewSilent(ctx.Err())
		}

		return err
	})
}

func (c *LogsCmd) stream(ctx context.Context, rt *local.Runtime) error {
	if c.Tail < 0 || c.Tail > 2000 {
		return eris.New("--tail must be between 1 and 2000")
	}

	opts := worldstatus.LogsOpts{TailLines: c.Tail, Follow: c.Follow, MissingIsError: true}
	if opts.TailLines == 0 {
		opts.TailLines = 100
	}

	if c.Instance != "" {
		opts.InstanceNames = []string{c.Instance}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	lines := make(chan worldstatus.LogLine)
	done := make(chan error, 1)

	go func() {
		if slices.Contains(rt.PlatformContainers(), c.Instance) {
			done <- rt.StreamContainerLogs(ctx, c.Instance, opts, lines)
		} else {
			done <- rt.StreamShardLogs(ctx, opts, lines)
		}
	}()

	enc := json.NewEncoder(os.Stdout)

	for line := range lines {
		var err error
		if c.JSON {
			err = enc.Encode(
				map[string]string{"instance": line.InstanceName, "time": line.Timestamp, "line": line.Line},
			)
		} else {
			_, err = fmt.Fprintln(os.Stdout, line.InstanceName, line.Line)
		}

		if err != nil {
			cancel()
			return errorspkg.JoinFailures(err, <-done)
		}
	}

	return <-done
}

// runLogSelectionEntry wires up the shard-reload callback and drops into the
// unified log picker. Shared by `world start` and `world logs`. 'r' reloads
// keeping state; ctrl+r purges first, scoped to just the highlighted instance.
func runLogSelectionEntry(
	ctx context.Context,
	rt *local.Runtime,
	cfg *service.Config,
	dockerClient *docker.Client,
) error {
	onReload := func(rctx context.Context, instanceIDs []string, purge bool) error {
		return reloadShards(rctx, rt, dockerClient, cfg, instanceIDs, purge)
	}

	return runShardLogSelectionLoop(ctx, rt, cfg, onReload)
}

// logTarget is one shard instance or platform container in the picker.
type logTarget struct {
	Instance  string // picker label, log target, and reload target
	Container string // non-shard container name (nats, db, a service); empty for shards
}

func (t logTarget) IsPlatform() bool { return t.Container != "" }

// buildLogTargets lists shard instances (one row per pool-expanded instance)
// then the platform containers (NATS, project DB, [[services]]), shards on top
// so the most-frequently-tailed items page first.
func buildLogTargets(rt *local.Runtime, cfg *service.Config) []logTarget {
	platforms := rt.PlatformContainers()

	out := make([]logTarget, 0, len(cfg.WorldToml.Shards)+len(platforms))
	for _, s := range cfg.WorldToml.Shards {
		out = append(out, logTarget{Instance: s.InstanceID})
	}

	for _, name := range platforms {
		out = append(out, logTarget{Instance: name, Container: name})
	}

	return out
}

// runShardLogSelectionLoop shows a picker with each pool instance as its own
// row plus an "All shards" aggregate. ENTER tails the selection, returning to
// the picker on exit. Reload actions target the highlighted instance.
func runShardLogSelectionLoop(
	ctx context.Context,
	rt *local.Runtime,
	cfg *service.Config,
	onReload func(ctx context.Context, instanceIDs []string, purge bool) error,
) error {
	targets := buildLogTargets(rt, cfg)

	for {
		idx, hotkey, err := selectLogTarget(ctx, targets, true)
		if err != nil {
			return errorspkg.NewSilent(err)
		}

		// Index 0 is "All shards" when includeAll=true; 1..N is each target.
		var sel *logTarget
		if idx > 0 {
			sel = &targets[idx-1]
		}

		if hotkey == hotkeyReload || hotkey == hotkeyPurgeReload {
			handleReloadHotkey(ctx, sel, onReload, hotkey == hotkeyPurgeReload)
			continue
		}

		streamer, reloadFn, extras := dispatchLogTarget(rt, cfg, sel, onReload)

		err = logtail.Run(ctx, streamer, reloadFn, extras)
		if err != nil {
			if eris.Is(err, context.Canceled) {
				return errorspkg.NewSilent(err)
			}

			return eris.Wrap(err, "tail logs")
		}
	}
}

// handleReloadHotkey processes the picker's `r` / ctrl+r hotkeys. Platform
// containers can't be reloaded from the dev loop (they are not shards) —
// surface that inline instead of silently no-op.
func handleReloadHotkey(
	ctx context.Context,
	sel *logTarget,
	onReload func(ctx context.Context, instanceIDs []string, purge bool) error,
	purge bool,
) {
	if sel != nil && sel.IsPlatform() {
		printer.Notificationf(
			"Reload not supported for %s — restart with `world stop && world start`\n",
			sel.Instance,
		)

		return
	}

	var instanceIDs []string

	label := "all shards"

	if sel != nil {
		instanceIDs = []string{sel.Instance}
		label = sel.Instance
	}

	action := "Reloading"
	if purge {
		action = "Reloading + purging"
	}

	printer.Infof("↻ %s %s...\n", action, label)

	if rerr := onReload(ctx, instanceIDs, purge); rerr != nil {
		printer.Errorf("Reload failed: %v\n", rerr)
	}
}

// dispatchLogTarget returns (streamer, reload) for the selected target.
// Platform containers stream directly and have no reload; shards reload the
// selected instance.
func dispatchLogTarget(
	rt *local.Runtime,
	cfg *service.Config,
	sel *logTarget,
	onReload func(ctx context.Context, instanceIDs []string, purge bool) error,
) (logtail.StreamFn, func(context.Context, bool) error, []logtail.ExtraAction) {
	if sel != nil && sel.IsPlatform() {
		name := sel.Container
		streamer := func(ctx context.Context, out chan<- worldstatus.LogLine) error {
			return rt.StreamContainerLogs(
				ctx,
				name,
				worldstatus.LogsOpts{TailLines: logtail.HistoryLines, Follow: true},
				out,
			)
		}

		return streamer, nil, nil
	}

	var (
		instanceNames        []string
		instanceIDsForReload []string
	)

	if sel != nil {
		instanceNames = []string{sel.Instance}
		instanceIDsForReload = []string{sel.Instance}
	}

	streamer := func(ctx context.Context, out chan<- worldstatus.LogLine) error {
		return rt.StreamShardLogs(ctx, worldstatus.LogsOpts{
			InstanceNames: instanceNames,
			Follow:        true,
			TailLines:     logtail.HistoryLines,
		}, out)
	}
	reloadFn := func(rctx context.Context, purge bool) error {
		return onReload(rctx, instanceIDsForReload, purge)
	}

	return streamer, reloadFn, debugActions(rt, cfg, sel)
}

func debugActions(rt *local.Runtime, cfg *service.Config, sel *logTarget) []logtail.ExtraAction {
	if sel == nil {
		// There is no single instance to control when tailing all shards.
		return nil
	}

	instance := sel.Instance
	api := local.ShardAPIURL(cfg.WorldToml.Project, instance)

	// Every key reads the instance's management listener and token from its container again: a
	// reload recreates the container, with the token of the run that reloads it.
	return debugActionsAt(func(ctx context.Context) cardinalv1connect.DebugServiceClient {
		at, err := rt.ShardManagement(ctx, instance)
		if err != nil {
			at = shardv2.Management{}
		}

		return debug.DialInstance(at, api, debug.ProtocolAuto)
	}, instance)
}

// debugActionsAt returns the tail view's debug hotkeys for a shard instance, whose debug service
// dial returns a client of. Each key asks the shard which debug service it speaks: the hotkeys
// drive a shard on the World host and one of the first Cardinal alike, as `world debug` does.
func debugActionsAt(
	dial func(ctx context.Context) cardinalv1connect.DebugServiceClient, instance string,
) []logtail.ExtraAction {
	bind := func(digit, label string, action debug.Action) logtail.ExtraAction {
		return logtail.ExtraAction{
			Binding: key.NewBinding(key.WithKeys(digit), key.WithHelp(digit, label)),
			Run: func(ctx context.Context) (string, error) {
				result, err := action(ctx, dial(ctx), instance)
				return result.Message, err
			},
		}
	}

	return []logtail.ExtraAction{
		bind("1", "resume", debug.Resume),
		bind("2", "pause", debug.Pause),
		bind("3", "step", debug.Step),
		bind("4", "reset", debug.Reset),
	}
}

// reloadExtraKeys binds the picker's reload hotkeys to their action tokens,
// taking the bindings from the same definition the tail view uses so 'r' means
// the same thing in both and the legend cannot drift from what is bound.
func reloadExtraKeys() []tablepageselect.ExtraKey {
	keys := logtail.DefaultReloadKeys()

	return []tablepageselect.ExtraKey{
		{Binding: keys.Reload, Action: hotkeyReload},
		{Binding: keys.PurgeReload, Action: hotkeyPurgeReload, Secondary: true},
	}
}

// Picker hotkey action tokens returned by RunWithHotkeys. 'r' rolls the
// shard keeping its state; ctrl+r wipes its state first — same
// split as the tail view's bindings.
const (
	hotkeyReload      = "reload"
	hotkeyPurgeReload = "reload-purge"
)

// selectLogTarget renders the picker over shards + platform containers.
// Each row is one target; "All shards" tops the list (platform containers are
// not included in the aggregate — they're noisy and unrelated to game logic).
func selectLogTarget(
	ctx context.Context,
	targets []logTarget,
	includeAll bool,
) (int, string, error) {
	rows := make([][]string, 0, len(targets)+1)
	if includeAll {
		rows = append(rows, []string{"All shards"})
	}

	for _, t := range targets {
		rows = append(rows, []string{t.Instance})
	}

	return tablepageselect.RunWithHotkeys(
		ctx,
		"Select instance to view logs",
		[]string{"Logs"},
		rows,
		0,
		reloadExtraKeys(),
	)
}
