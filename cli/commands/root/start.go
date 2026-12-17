package root

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/dependency"
	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/local"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/internal/tui/component/phasebox"
	"github.com/argus-labs/world-engine/cli/internal/tui/style"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

type StartCmd struct {
	Debug bool `help:"Enable debug mode" default:"true" negatable:""`
}

// Run brings the world up on Docker and stays attached: the edge proxy lives in
// this process, so Ctrl+C (or quitting the log picker) stops the containers again,
// keeping their volumes, like `docker compose up`.
func (c *StartCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("start-world-command", map[string]any{
		"debug": c.Debug,
	})

	return withWorldRuntime(ctx, worldRuntimeOpts{
		deps:  []dependency.Dependency{dependency.Git, dependency.Docker, dependency.DockerDaemon},
		debug: c.Debug,
	}, func(rt *local.Runtime, cfg *service.Config, dockerClient *docker.Client) error {
		warnConfigDBOverrides(cfg.WorldToml)

		err := c.run(ctx, rt, cfg, dockerClient)
		if err != nil && clierr.ShouldPrint(err) {
			printer.Notificationln("(run `world purge` to clear local state)")
		}

		return err
	})
}

func (c *StartCmd) run(
	ctx context.Context,
	rt *local.Runtime,
	cfg *service.Config,
	dockerClient *docker.Client,
) error {
	targets, err := resolveReloadTargets(cfg, nil)
	if err != nil {
		return err
	}

	dockerServices := service.ShardBuildServices(cfg, targets.shardIDs...)

	// One dashboard spans every box (Image Pull, Build, Platform, Shards,
	// Services); Complete hands the terminal back before the log picker.
	dash := phasebox.Start(ctx, progressForTerminal())
	defer dash.Complete()

	var (
		notReady *shardsNotReadyError
		edgeErr  <-chan error
	)

	err = bringUp(ctx, dash, rt, dockerClient, cfg, dockerServices, func() error {
		// Instances that never answered are not a reason to stop: the picker below is
		// where their crash is read, and stopping would take `world logs` down with it.
		if deployErr := deployShardImages(dash, rt, targets, false); deployErr != nil {
			if nr, ok := errors.AsType[*shardsNotReadyError](deployErr); ok {
				notReady = nr
			} else {
				return fmt.Errorf("initial shard deploy: %w", deployErr)
			}
		}

		if err := deployServices(dash, rt, dockerClient, cfg); err != nil {
			return fmt.Errorf("initial service deploy: %w", err)
		}

		// The edge is the only entry point; it dies with this process. Binding first
		// makes a taken port this call's error, not a goroutine's later.
		var err error

		edgeErr, err = rt.StartEdge(ctx)
		if err != nil {
			return fmt.Errorf("start edge: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}
	defer rt.StopEdge()

	dash.Complete()
	// Its own box: the dashboard's width is frozen by now. 0 width = not a terminal.
	width, _, _ := term.GetSize(int(os.Stdout.Fd()))
	printer.Infoln(endpointsBox(endpointList(cfg), width))

	if notReady != nil {
		printer.Errorf("%v\n", notReady)
	}

	err = attachUntilExit(ctx, edgeErr, func(pickCtx context.Context) error {
		return runLogSelectionEntry(pickCtx, rt, cfg, dockerClient)
	})

	return stopOnExit(ctx, rt, cfg, err)
}

func attachUntilExit(
	ctx context.Context,
	edgeErr <-chan error,
	runPicker func(context.Context) error,
) error {
	if progressForTerminal() == phasebox.TTY {
		return runLogSelectionWithEdge(ctx, edgeErr, runPicker)
	}

	// No input device: keep the proxy alive until shutdown or a listener failure.
	select {
	case <-ctx.Done():
		return nil
	case err := <-edgeErr:
		return err
	}
}

// runLogSelectionWithEdge runs the interactive picker and cancels it immediately if the
// background edge proxy exits unexpectedly so the user is not stuck in a dead world.
func runLogSelectionWithEdge(
	ctx context.Context,
	edgeErr <-chan error,
	runPicker func(context.Context) error,
) error {
	pickCtx, cancelPicker := context.WithCancel(ctx)
	defer cancelPicker()

	pickerDone := make(chan struct{})
	edgeFailureCh := make(chan error, 1)

	var wg sync.WaitGroup

	wg.Go(func() {
		select {
		case failure := <-edgeErr:
			edgeFailureCh <- failure

			cancelPicker()
		case <-pickerDone:
		}
	})

	err := runPicker(pickCtx)

	close(pickerDone)
	wg.Wait()

	var (
		edgeFailure error
		received    bool
	)

	select {
	case edgeFailure, received = <-edgeFailureCh:
	default:
	}

	if !received {
		select {
		case edgeFailure = <-edgeErr:
		default:
		}
	}

	if edgeFailure != nil {
		err = clierr.JoinFailures(err, fmt.Errorf("edge proxy stopped: %w", edgeFailure))
	}

	return err
}

func stopOnExit(ctx context.Context, rt *local.Runtime, cfg *service.Config, err error) error {
	if ctx.Err() != nil {
		err = clierr.JoinFailures(ctx.Err(), err)
	}

	// Attached semantics: leaving world start stops the world, volumes stay.
	stopCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	rt.StopEdge()

	if stopErr := stopWorld(stopCtx, rt, cfg); stopErr != nil {
		return clierr.JoinFailures(err, fmt.Errorf("stop world: %w", stopErr))
	}

	return err
}

// platformRuntime is the part of the runtime a start brings up, and takes down again when the
// start fails. *local.Runtime satisfies it; tests substitute a fake.
type platformRuntime interface {
	worldStopper
	IsRunning(ctx context.Context) (bool, error)
	StartPlatform(ctx context.Context, step func(string)) error
}

// bringUp starts the world up to the point where `world start` commits to it: it builds the shard
// images while the platform starts, and then calls deploy for the rest. A start that fails at any
// step stops what it started: when the platform was not running before it, every container of the
// project is stopped again (volumes kept), so a failed start does not leave NATS, Postgres and the
// services holding their ports. A platform that was already running, which another `world start`
// brought up, is left running.
func bringUp(
	ctx context.Context,
	dash *phasebox.Dashboard,
	rt platformRuntime,
	builder shardBuilder,
	cfg *service.Config,
	dockerServices []service.Service,
	deploy func() error,
) (err error) {
	wasRunning, err := rt.IsRunning(ctx)
	if err != nil {
		return fmt.Errorf("check world status: %w", err)
	}

	started := false // the platform was asked to start, and may have come up in part

	defer func() {
		if err == nil || !started || wasRunning {
			return
		}

		dash.Complete() // stopWorld draws its own box; two live dashboards would fight

		// The start's own context may be what ended it (Ctrl+C), and the stop must still run.
		stopCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		if stopErr := stopWorld(stopCtx, rt, cfg); stopErr != nil {
			printer.Errorf("Stop failed: %v\n", stopErr)
		}
	}()

	if started, err = buildAndStartPlatform(ctx, dash, rt, builder, cfg, dockerServices); err != nil {
		return err
	}

	return deploy()
}

// buildAndStartPlatform pulls required images, then builds shard images concurrently
// with starting the platform containers (NATS, Postgres, image-kind services). It reports
// whether it asked the platform to start, which a failed pull does not.
func buildAndStartPlatform(
	ctx context.Context,
	dash *phasebox.Dashboard,
	rt platformRuntime,
	builder shardBuilder,
	cfg *service.Config,
	dockerServices []service.Service,
) (bool, error) {
	pullServices := append(slices.Clone(dockerServices), service.PlatformServices(cfg)...)
	if err := pullBuildDeps(ctx, dash, builder, pullServices); err != nil {
		return false, err
	}

	// Build while NATS and Postgres come up; shards deploy only after a good build.
	buildBox := dash.Open("Build")

	buildDone := make(chan error, 1)
	go func() { buildDone <- buildShardImages(buildBox, builder, dockerServices) }()

	platformErr := startPlatform(dash, rt, cfg)

	buildErr := <-buildDone
	if buildErr != nil {
		buildErr = fmt.Errorf("initial shard build: %w", buildErr)
	}

	if platformErr != nil || buildErr != nil {
		// They ran concurrently, so report both: the Build box only says "see error below".
		return true, clierr.JoinFailures(platformErr, buildErr)
	}

	return true, nil
}

// startPlatform starts the network, NATS, Postgres and image-kind services in a "Platform" box.
func startPlatform(dash *phasebox.Dashboard, rt platformRuntime, cfg *service.Config) error {
	if err := dash.Run("Platform",
		func(ctx context.Context, sess phasebox.Session) error {
			tracker := phasebox.NewStepTracker(sess)
			if err := rt.StartPlatform(ctx, tracker.Next); err != nil {
				tracker.Failed(err)
				return err
			}

			tracker.Done()

			return nil
		},
		func(elapsed time.Duration) string {
			return fmt.Sprintf("ready — %s (%s)", cfg.WorldToml.Project, elapsed.Round(time.Second))
		},
	); err != nil {
		return fmt.Errorf("start platform: %w", err)
	}

	return nil
}

// deployServices builds and (re)creates path-kind [[services]] in a "Services" box; no-op without any.
func deployServices(
	dash *phasebox.Dashboard,
	rt *local.Runtime,
	dockerClient *docker.Client,
	cfg *service.Config,
) error {
	pathKind := service.SourceGameServices(cfg)
	if len(pathKind) == 0 {
		return nil
	}

	return dash.Run("Services",
		func(ctx context.Context, sess phasebox.Session) error {
			if err := dockerClient.PullImages(ctx, pathKind, phasebox.PullProgress(sess)); err != nil {
				return fmt.Errorf("pull service build dependencies: %w", err)
			}

			imageNames := docker.WorldBuildImageNames(pathKind)
			if err := dockerClient.BuildWorldImages(
				ctx,
				pathKind,
				phasebox.BuildProgress(sess, imageNames),
			); err != nil {
				return fmt.Errorf("build service images: %w", err)
			}

			sess.UpsertRow("deploy", "Starting containers", "", phasebox.Active)

			if err := rt.DeployServices(ctx); err != nil {
				return fmt.Errorf("deploy services: %w", err)
			}

			sess.UpsertRow("deploy", "Starting containers", "", phasebox.Done)

			return nil
		},
		func(elapsed time.Duration) string {
			return fmt.Sprintf("deployed %d service(s) (%s)", len(pathKind), elapsed.Round(time.Second))
		},
	)
}

// endpoint is one "where things are" entry; the label is shown as "<label>: ".
type endpoint struct{ label, addr string }

// endpointList is the static "where things are" list printed after the dashboard.
func endpointList(cfg *service.Config) []endpoint {
	eps := []endpoint{
		{"API", fmt.Sprintf("%s/%s/<instance>", local.APIEndpoint, cfg.WorldToml.Project)},
		{"NATS", local.NatsHostURL},
	}
	if service.NeedsAutoProjectDB(cfg.WorldToml) {
		eps = append(eps, endpoint{
			"Project DB", service.ProjectDBHostDSN(local.DBEndpoint, cfg.WorldToml.Project),
		})
	}

	// The management listener's token stays in the container. Live commands and the log view's
	// hotkeys read it from there, and nothing prints it.
	for i, sh := range cfg.WorldToml.Shards {
		addr := fmt.Sprintf("127.0.0.1:%d (direct)", service.ShardHostPort(i))
		if cfg.ManagementToken != "" {
			addr += fmt.Sprintf(", management 127.0.0.1:%d", service.ManagementHostPort(i))
		}

		eps = append(eps, endpoint{sh.InstanceID, addr})
	}

	for _, gs := range cfg.WorldToml.Services {
		for _, port := range gs.Ports {
			eps = append(eps, endpoint{gs.ID, fmt.Sprintf("localhost:%d", port)})
		}
	}

	return eps
}

// endpointsBox boxes the endpoints, capped at termWidth (0 = no cap). Addresses
// share one column, sized to the longest label — instance IDs are arbitrarily
// long, so a fixed indent misaligns them. Lines that don't fit wrap under that
// column instead of being cut; a label too wide for the box drops the indent.
func endpointsBox(eps []endpoint, termWidth int) string {
	pad := 0
	for _, e := range eps {
		pad = max(pad, ansi.StringWidth(e.label)+1) // +1 for the colon
	}

	lines := make([]string, len(eps))
	for i, e := range eps {
		lines[i] = fmt.Sprintf("%-*s %s", pad, e.label+":", e.addr)
	}

	var opts style.BoxOpts
	if inner := termWidth - style.BoxChrome; termWidth > 0 && inner > 0 {
		opts.MaxWidth = termWidth

		hang := pad + 1
		if hang >= inner {
			hang = 0
		}

		indent := strings.Repeat(" ", hang)

		for i, line := range lines {
			if ansi.StringWidth(line) > inner {
				lines[i] = strings.ReplaceAll(ansi.Wrap(line, inner-hang, "/"), "\n", "\n"+indent)
			}
		}
	}

	out, _ := style.MultiSectionBoxOpts(
		[]style.Section{{Title: "Endpoints", Body: strings.Join(lines, "\n")}}, opts,
	)

	return out
}

// warnConfigDBOverrides notes any POSTGRES_* env a config_db service declares:
// world start always overrides them with the shared-DB defaults, so a user's
// values would otherwise be silently discarded.
func warnConfigDBOverrides(cfg worldtoml.Config) {
	for _, svc := range cfg.Services {
		if !svc.ConfigDB {
			continue
		}

		for _, key := range []string{"POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB"} {
			if _, ok := svc.Env[key]; ok {
				printer.Notificationf(
					"config_db service %q sets %s in [[services.env]]; world start overrides it with the shared-DB default.\n",
					svc.ID,
					key,
				)
			}
		}
	}
}
