package docker

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
)

// maxLogTailLines is the maximum number of log lines to return from a container,
// preventing excessive log streaming with AI agents.
const maxLogTailLines = 2000

// maxLogBytes is the maximum total bytes to read from container logs (10MB),
// protecting against OOM if log lines are extremely long.
const maxLogBytes = 10 * 1024 * 1024

// clampTailLines bounds a requested history: 0 or less means the default, and
// anything larger than maxLogTailLines is capped.
func clampTailLines(tail int) int {
	if tail <= 0 || tail > maxLogTailLines {
		return maxLogTailLines
	}

	return tail
}

// maxLogLineBytes caps one streamed log line; longer lines end the scan.
const maxLogLineBytes = 1024 * 1024

func (c *Client) containerExists(ctx context.Context, containerName string) (bool, error) {
	_, err := c.client.ContainerInspect(ctx, containerName, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return false, nil
		}

		return false, eris.Wrapf(err, "Failed to inspect container %s", containerName)
	}

	return true, nil
}

// removeContainer stops and removes a container; with keepVolumes false its named
// volumes go too. A missing container is a no-op. A container labelled with another
// project is an error: names join project and id with hyphens, so project "demo"
// shard "game-api" and project "demo-game" shard "api" share a name. Stop and remove
// target the inspected container's ID, not the name, so a container that takes the
// name after the ownership check is never touched.
func (c *Client) removeContainer(ctx context.Context, name string, keepVolumes bool) error {
	res, err := c.client.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil
		}

		return eris.Wrapf(err, "inspect container %s", name)
	}

	if cfg := res.Container.Config; cfg != nil {
		project := c.cfg.WorldToml.Project
		if owner, ok := cfg.Labels[service.ProjectLabel]; ok && owner != project {
			return eris.Errorf(
				"container %s belongs to project %q, not %q; rename a shard or service in world.toml so the names differ",
				name,
				owner,
				project,
			)
		}
	}

	// A container that disappears after the inspect is already gone, which is the goal.
	id := res.Container.ID
	if _, err := c.client.ContainerStop(ctx, id, stopOptions()); err != nil && !cerrdefs.IsNotFound(err) {
		return eris.Wrapf(err, "stop container %s", name)
	}

	if _, err := c.client.ContainerRemove(ctx, id, client.ContainerRemoveOptions{}); err != nil &&
		!cerrdefs.IsNotFound(err) {
		return eris.Wrapf(err, "remove container %s", name)
	}

	if keepVolumes {
		return nil
	}

	for _, m := range res.Container.Mounts {
		if m.Type != mount.TypeVolume || m.Name == "" {
			continue
		}

		if _, err := c.client.VolumeRemove(
			ctx,
			m.Name,
			client.VolumeRemoveOptions{Force: true},
		); err != nil &&
			!cerrdefs.IsNotFound(err) {
			return eris.Wrapf(err, "remove volume %s", m.Name)
		}
	}

	return nil
}

// InspectContainer inspects a Docker container by name and returns its inspection data.
func (c *Client) InspectContainer(ctx context.Context, containerName string) (container.InspectResponse, error) {
	inspect, err := c.client.ContainerInspect(ctx, containerName, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, eris.Wrapf(err, "failed to inspect container %s", containerName)
	}

	return inspect.Container, nil
}

// CardinalHostPort returns the 127.0.0.1 port bound to a shard container's :8080,
// so callers never depend on the index formula. A stopped container has no live
// NetworkSettings, so the binding it was created with is read from its HostConfig.
func (c *Client) CardinalHostPort(ctx context.Context, containerName string) (int, error) {
	inspect, err := c.InspectContainer(ctx, containerName)
	if err != nil {
		return 0, err
	}

	return cardinalHostPortFromInspect(containerName, inspect)
}

func cardinalHostPortFromInspect(containerName string, inspect container.InspectResponse) (int, error) {
	debugPort := network.MustParsePort(strconv.Itoa(service.CardinalPort) + "/tcp")

	var bindings []network.PortBinding
	if inspect.NetworkSettings != nil {
		bindings = inspect.NetworkSettings.Ports[debugPort]
	}

	if len(bindings) == 0 && inspect.HostConfig != nil {
		bindings = inspect.HostConfig.PortBindings[debugPort]
	}

	if len(bindings) == 0 {
		return 0, eris.Errorf("container %s has no host port for %s", containerName, debugPort)
	}

	hostPort, err := strconv.Atoi(bindings[0].HostPort)
	if err != nil {
		return 0, eris.Wrapf(
			err,
			"container %s invalid host port %q for %s",
			containerName,
			bindings[0].HostPort,
			debugPort,
		)
	}

	return hostPort, nil
}

// ErrNoManagement reports a shard container whose management listener `world start` did not
// publish: one created by a CLI from before the listener was published.
var ErrNoManagement = eris.New("the shard container publishes no management listener")

// ShardManagement returns where the management listener of a shard container is, as
// http://127.0.0.1:<port>, and its bearer token: what the `world start` that created the
// container gave it, read back from the container itself, so that any later CLI run finds them.
// The token is a credential: never print it.
func (c *Client) ShardManagement(ctx context.Context, containerName string) (string, string, error) {
	inspect, err := c.InspectContainer(ctx, containerName)
	if err != nil {
		return "", "", err
	}

	return shardManagementFromInspect(containerName, inspect)
}

func shardManagementFromInspect(containerName string, inspect container.InspectResponse) (string, string, error) {
	port := network.MustParsePort(strconv.Itoa(service.ManagementPort) + "/tcp")

	var bindings []network.PortBinding
	if inspect.NetworkSettings != nil {
		bindings = inspect.NetworkSettings.Ports[port]
	}

	if len(bindings) == 0 && inspect.HostConfig != nil {
		bindings = inspect.HostConfig.PortBindings[port]
	}

	var token string

	if inspect.Config != nil {
		for _, kv := range inspect.Config.Env {
			if value, ok := strings.CutPrefix(kv, service.ManagementTokenEnvVar+"="); ok {
				token = value
			}
		}
	}

	if len(bindings) == 0 || token == "" {
		return "", "", eris.Wrapf(ErrNoManagement, "container %s", containerName)
	}

	hostPort, err := strconv.Atoi(bindings[0].HostPort)
	if err != nil {
		return "", "", eris.Wrapf(err, "container %s invalid host port %q for %s",
			containerName, bindings[0].HostPort, port)
	}

	return "http://127.0.0.1:" + strconv.Itoa(hostPort), token, nil
}

// tailContainerLogs returns the last tailLines of demuxed stdout+stderr for one container.
func (c *Client) tailContainerLogs(ctx context.Context, containerName string, tailLines int) (string, error) {
	if containerName == "" {
		return "", eris.New("container name cannot be empty")
	}

	opts := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Timestamps: false,
		Follow:     false,
		Tail:       strconv.Itoa(clampTailLines(tailLines)),
	}

	reader, err := c.client.ContainerLogs(ctx, containerName, opts)
	if err != nil {
		return "", eris.Wrapf(err, "failed to fetch logs for container %s", containerName)
	}
	defer reader.Close()

	limitedReader := io.LimitReader(reader, maxLogBytes)

	var buf bytes.Buffer
	if _, err := stdcopy.StdCopy(&buf, &buf, limitedReader); err != nil {
		return "", eris.Wrapf(err, "failed to read logs for container %s", containerName)
	}

	return buf.String(), nil
}

// startContainer creates the container if missing, then starts it. With fresh set it always
// creates the container and starts it by the new ID, so a container that took the name since it
// was removed is never started: the create fails on the name instead.
func (c *Client) startContainer(ctx context.Context, svc service.Service, fresh bool) error {
	ref := svc.Name

	exist := false

	if !fresh {
		var err error
		if exist, err = c.containerExists(ctx, svc.Name); err != nil {
			return err
		}
	}

	if !exist {
		res, err := c.client.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config:           &svc.Config,
			HostConfig:       &svc.HostConfig,
			NetworkingConfig: &svc.NetworkingConfig,
			Platform:         &svc.Platform,
			Name:             svc.Name,
		})
		if err != nil {
			if fresh && cerrdefs.IsConflict(err) {
				return eris.Wrapf(
					err,
					"create container %s: another container took the name during the recreate",
					svc.Name,
				)
			}

			return eris.Wrapf(err, "create container %s", svc.Name)
		}

		ref = res.ID
	}

	if _, err := c.client.ContainerStart(ctx, ref, client.ContainerStartOptions{}); err != nil {
		return eris.Wrapf(err, "start container %s", svc.Name)
	}

	return nil
}

// stopGraceSeconds is how long a stop waits after SIGINT before Docker kills the container. A
// shard's clean shutdown takes up to two of its host's shutdown bounds (15 s each by default):
// the links, then the sessions' last frames and the journal's last snapshot. Docker's own default
// of 10 s would kill it before the snapshot, and a shard killed that way refuses to start again
// on a rebuilt image, which cannot recover history another build logged.
const stopGraceSeconds = 35

// stopOptions stops a container the way a shard stops cleanly: SIGINT, then stopGraceSeconds.
func stopOptions() client.ContainerStopOptions {
	grace := stopGraceSeconds

	return client.ContainerStopOptions{Signal: "SIGINT", Timeout: &grace}
}

// stopContainer sends SIGINT and waits for exit; a missing container is a no-op.
func (c *Client) stopContainer(ctx context.Context, name string) error {
	exist, err := c.containerExists(ctx, name)
	if err != nil || !exist {
		return err
	}

	if _, err := c.client.ContainerStop(ctx, name, stopOptions()); err != nil {
		return eris.Wrapf(err, "stop container %s", name)
	}

	return nil
}

// LogEntry is one demuxed container log line.
type LogEntry struct {
	Container string
	Timestamp time.Time // zero when Docker gave none
	Line      string
}

// StreamContainerLogs tails a container's stdout+stderr into out, following live
// output when follow is set, until the stream ends or ctx is cancelled.
func (c *Client) StreamContainerLogs(
	ctx context.Context,
	name string,
	tail int,
	follow bool,
	out chan<- LogEntry,
) error {
	rc, err := c.client.ContainerLogs(ctx, name, client.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true, Timestamps: true, Follow: follow,
		Tail: strconv.Itoa(clampTailLines(tail)),
	})
	if err != nil {
		return eris.Wrapf(err, "logs for %s", name)
	}
	defer rc.Close()

	pr, pw := io.Pipe()
	// Closing rc does not unblock a demux write already parked in pw.Write, so the
	// reader end must be closed too or the goroutine and the pipe leak per tail.
	defer pr.Close()

	go func() {
		_, err := stdcopy.StdCopy(pw, pw, rc)
		_ = pw.CloseWithError(err)
	}()

	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 64*1024), maxLogLineBytes)

	for sc.Scan() {
		entry := LogEntry{Container: name, Line: sc.Text()}
		if ts, rest, ok := strings.Cut(entry.Line, " "); ok {
			if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
				entry.Timestamp, entry.Line = t, rest
			}
		}

		select {
		case out <- entry:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return eris.Wrapf(err, "read logs for %s", name)
	}

	return ctx.Err()
}
