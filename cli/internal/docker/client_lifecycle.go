package docker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/argus-labs/world-engine/cli/internal/docker/service"
)

const (
	readyTimeout = 5 * time.Minute
	probeTimeout = 2 * time.Second
	// crashLoopRestarts is how many policy restarts during a readiness wait mean a
	// crash loop. Earlier restarts may be a dependency that was not up yet.
	crashLoopRestarts = 3
	// stablePolls is how many consecutive running polls a probe-less container needs
	// before it counts as ready, so a process that dies after a second is caught.
	stablePolls = 3

	// ContainerRunning is Docker's running container state.
	ContainerRunning = "running"
)

// probeClient has no keep-alives: each probe must make a fresh connection, or a pooled
// one to a container that has since died would answer for it.
//
//nolint:gochecknoglobals // a stateless client shared by every readiness probe
var probeClient = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

// RecreateContainers replaces containers: it removes each one it owns, keeping volumes (see
// removeContainer), then creates and starts a fresh container per service in dependency order:
// NATS, then the project DB, then [[services]] in declaration order (each waiting for readiness),
// then shards concurrently. It never adopts a container it did not create: if another container
// takes a name between the remove and the create, the create fails rather than starting that
// container.
func (c *Client) RecreateContainers(ctx context.Context, services []service.Service, progress func(Progress)) error {
	names := make([]string, 0, len(services))
	for _, s := range services {
		names = append(names, s.Name)
	}

	if err := c.RemoveContainers(ctx, names, true, nil); err != nil {
		return err
	}

	return c.startContainers(ctx, services, progress)
}

// startContainers creates and starts services in dependency order.
func (c *Client) startContainers(
	ctx context.Context,
	services []service.Service,
	progress func(Progress),
) error {
	progress = synchronized(progress)

	byRole := map[string][]service.Service{}
	for _, s := range services {
		byRole[s.Labels[service.RoleLabel]] = append(byRole[s.Labels[service.RoleLabel]], s)
	}

	startAndWait := func(svc service.Service) error {
		notify(progress, Progress{Name: svc.Name, State: StateStarting})

		if err := c.startContainer(ctx, svc); err != nil {
			notify(progress, Progress{Name: svc.Name, State: StateStarting, Err: err})
			return err
		}

		if err := c.waitForReady(ctx, svc); err != nil {
			notify(progress, Progress{Name: svc.Name, State: StateStarting, Err: err})
			return err
		}

		notify(progress, Progress{Name: svc.Name, State: StateStarted})

		return nil
	}

	for _, role := range []string{service.RoleNATS, service.RoleDB, service.RoleService} {
		for _, svc := range byRole[role] {
			if err := startAndWait(svc); err != nil {
				return fmt.Errorf("start %s: %w", svc.Name, err)
			}
		}
	}

	shards := byRole[service.RoleShard]
	errs := make([]error, len(shards))

	var wg sync.WaitGroup
	for i, svc := range shards {
		wg.Go(func() {
			notify(progress, Progress{Name: svc.Name, State: StateStarting})

			if err := c.startContainer(ctx, svc); err != nil {
				notify(progress, Progress{Name: svc.Name, State: StateStarting, Err: err})
				errs[i] = fmt.Errorf("start %s: %w", svc.Name, err)

				return
			}

			notify(progress, Progress{Name: svc.Name, State: StateStarted})
		})
	}

	wg.Wait()

	return errors.Join(errs...)
}

// waitForReady blocks until the container's Docker health is "healthy", or its
// ReadyURL answers, or it is running and declares neither. It delegates to
// waitContainerReady, polling the Docker state once per second.
func (c *Client) waitForReady(ctx context.Context, svc service.Service) error {
	return waitContainerReady(ctx, c.client, c.logContainerDebugInfo, time.Second, svc)
}

type readinessTracker struct {
	svc          service.Service
	baseRestarts int
	stable       int
	lastRestarts int
	lastExit     int
	sawExit      bool // Docker resets ExitCode to 0 on each policy restart
}

// evaluate inspects one container state sample and reports (ready, err).
func (t *readinessTracker) evaluate(ctx context.Context, res client.ContainerInspectResult) (bool, error) {
	st := res.Container.State
	if st == nil {
		return false, nil
	}

	restarts := res.Container.RestartCount - t.baseRestarts
	if st.Restarting {
		t.lastExit, t.sawExit = st.ExitCode, true
	}

	if restarts >= crashLoopRestarts {
		if t.sawExit {
			return false, fmt.Errorf("%s crash-looping: %d restarts, last exit code %d",
				t.svc.Name, restarts, t.lastExit)
		}

		return false, fmt.Errorf("%s crash-looping: %d restarts", t.svc.Name, restarts)
	}

	if st.Status == container.StateExited {
		return false, fmt.Errorf("%s exited with code %d", t.svc.Name, st.ExitCode)
	}

	if restarts != t.lastRestarts || !st.Running || st.Restarting {
		t.lastRestarts, t.stable = restarts, 0
		return false, nil
	}

	return t.checkProbe(ctx, st), nil
}

func (t *readinessTracker) checkProbe(ctx context.Context, st *container.State) bool {
	switch {
	case st.Health != nil:
		return st.Health.Status == container.Healthy
	case t.svc.ReadyURL != "":
		return httpReady(ctx, t.svc.ReadyURL)
	default:
		t.stable++
		return t.stable >= stablePolls
	}
}

// waitContainerReady polls cli every poll until the container is ready, ctx ends,
// or it crashed. Platform containers run unless-stopped, so a boot crash shows as
// "restarting" with a growing RestartCount rather than "exited"; crashLoopRestarts
// restarts since this start fail the wait, with the exit code when a poll saw it.
// Shards (policy "no") are started without this wait. logDebug dumps state and
// tail logs on failure; it is a callback so the loop can run against a fake daemon.
func waitContainerReady(
	ctx context.Context,
	cli dockerContainerClient,
	logDebug func(name string),
	poll time.Duration,
	svc service.Service,
) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	// RestartCount is lifetime and survives a start of an existing container, so count from here.
	baseline, err := cli.ContainerInspect(ctx, svc.Name, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect %s: %w", svc.Name, err)
	}

	tracker := readinessTracker{svc: svc, baseRestarts: baseline.Container.RestartCount}

	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				return ctx.Err()
			}

			logDebug(svc.Name)

			return fmt.Errorf("timeout waiting for %s to become ready: %w", svc.Name, ctx.Err())
		case <-ticker.C:
			sample, err := cli.ContainerInspect(ctx, svc.Name, client.ContainerInspectOptions{})
			if err != nil {
				return fmt.Errorf("inspect %s: %w", svc.Name, err)
			}

			ready, evalErr := tracker.evaluate(ctx, sample)
			if evalErr != nil {
				logDebug(svc.Name)
				return evalErr
			}

			if ready {
				return nil
			}
		}
	}
}

// httpReady reports whether url answers 2xx. Docker's port proxy accepts a TCP
// connection the moment the container starts, so only a reply from the process inside
// proves it is serving, and NATS's /healthz answers non-2xx while it is still unhealthy.
func httpReady(ctx context.Context, url string) bool {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}

	resp, err := probeClient.Do(req)
	if err != nil {
		return false
	}

	_ = resp.Body.Close()

	return resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
}

// logContainerDebugInfo logs state and the last log lines after a readiness failure.
func (c *Client) logContainerDebugInfo(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if st, err := c.ContainerState(ctx, name); err == nil {
		c.logger.Warn(
			"container state",
			"container",
			name,
			"status",
			st.Status,
			"health",
			st.Health,
			"exit",
			st.ExitCode,
		)
	}

	if logs, err := c.tailContainerLogs(ctx, name, 10); err == nil && logs != "" {
		c.logger.Warn("container logs", "container", name, "logs", logs)
	}
}

// StopContainers stops containers concurrently; missing ones are skipped. Volumes stay.
func (c *Client) StopContainers(ctx context.Context, names []string, progress func(Progress)) error {
	progress = synchronized(progress)
	errs := make([]error, len(names))

	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			notify(progress, Progress{Name: name, State: StateStopping})

			if err := c.stopContainer(ctx, name); err != nil {
				notify(progress, Progress{Name: name, State: StateStopping, Err: err})
				errs[i] = err

				return
			}

			notify(progress, Progress{Name: name, State: StateStopped})
		})
	}

	wg.Wait()

	return errors.Join(errs...)
}

// RemoveContainers stops and removes containers concurrently; keepVolumes false
// also removes their named volumes.
func (c *Client) RemoveContainers(
	ctx context.Context,
	names []string,
	keepVolumes bool,
	progress func(Progress),
) error {
	progress = synchronized(progress)
	errs := make([]error, len(names))

	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			notify(progress, Progress{Name: name, State: StateRemoving})

			if err := c.removeContainer(ctx, name, keepVolumes); err != nil {
				notify(progress, Progress{Name: name, State: StateRemoving, Err: err})
				errs[i] = err

				return
			}

			notify(progress, Progress{Name: name, State: StateRemoved})
		})
	}

	wg.Wait()

	return errors.Join(errs...)
}

// ContainerState is the subset of docker inspect that status and readiness read.
type ContainerState struct {
	Name          string
	Image         string
	Running       bool
	Status        string // created, running, exited, ...
	Health        string // "" when the image has no healthcheck
	ExitCode      int
	StartedAt     time.Time
	RestartCount  int
	Labels        map[string]string
	WorldHostPort int // host port bound to :8080/tcp, or 0 when absent
}

// ContainerState inspects one container by name.
func (c *Client) ContainerState(ctx context.Context, name string) (ContainerState, error) {
	res, err := c.client.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return ContainerState{}, fmt.Errorf("inspect %s: %w", name, err)
	}

	cont := res.Container

	out := ContainerState{Name: name, RestartCount: cont.RestartCount}
	if cont.Config != nil {
		out.Image = cont.Config.Image
		out.Labels = cont.Config.Labels
	}

	if st := cont.State; st != nil {
		out.Running = st.Running
		out.Status = string(st.Status)

		out.ExitCode = st.ExitCode
		if st.Health != nil {
			out.Health = string(st.Health.Status)
		}

		if t, err := time.Parse(time.RFC3339Nano, st.StartedAt); err == nil {
			out.StartedAt = t
		}
	}

	if port, err := worldHostPortFromInspect(name, cont); err == nil {
		out.WorldHostPort = port
	}

	return out, nil
}

// ContainerSummary is one row of docker ps for a project.
type ContainerSummary struct {
	Name   string
	Image  string
	State  string // running, exited, ...
	Labels map[string]string
}

// ListProjectContainers returns every container (running or not) labelled with the project.
func (c *Client) ListProjectContainers(ctx context.Context, project string) ([]ContainerSummary, error) {
	res, err := c.client.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", service.ProjectLabel+"="+project),
	})
	if err != nil {
		return nil, fmt.Errorf("list containers for project %q: %w", project, err)
	}

	out := make([]ContainerSummary, 0, len(res.Items))
	for _, it := range res.Items {
		name := ""
		if len(it.Names) > 0 {
			name = strings.TrimPrefix(it.Names[0], "/")
		}

		out = append(out, ContainerSummary{Name: name, Image: it.Image, State: string(it.State), Labels: it.Labels})
	}

	return out, nil
}
