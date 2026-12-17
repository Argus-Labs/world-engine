package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/argus-labs/world-engine/cli/internal/docker/service"
)

// ErrNoShardContainer reports a shard instance that has no container: `world start` has not run
// it, or `world purge` removed it.
var ErrNoShardContainer = errors.New("the shard instance has no container")

// ErrShardRunning reports a shard instance whose container is running: the shard holds its
// journal, which nothing else may open.
var ErrShardRunning = errors.New("the shard instance is running")

// ErrNoShardJournal reports a shard container that keeps no journal in a volume of its own: one
// that a CLI from before the journal volume created.
var ErrNoShardJournal = errors.New("the shard container keeps no journal volume")

// shardModeRemoveTimeout bounds the removal of a shard-mode container once its mode has ended,
// or the caller gave up on it.
const shardModeRemoveTimeout = 30 * time.Second

// shardModeCopyDrainTimeout bounds waiting for stdcopy.StdCopy to unwind on cancellation or error
// after the container is removed and the attached stream is closed, so a blocked stdout/stderr
// writer (such as a stalled pager pipe) cannot hang Ctrl-C.
const shardModeCopyDrainTimeout = 2 * time.Second

// ShardJournal is the journal `world start` keeps for one shard instance, in the instance's
// volume, and what last ran on it: the image of the instance's container, under the
// container's environment.
type ShardJournal struct {
	// Project and Instance name the shard instance.
	Project  string
	Instance string
	// Container is the instance's container.
	Container string
	// Volume is the named volume that holds the journal. A mode run on the journal finds it at
	// service.ShardJournalDir.
	Volume string
	// Image is the ID of the image the container was created from, which a rebuild does not
	// change, and ImageName the name the container was created with, for a person to read.
	Image     string
	ImageName string
	// Env is the container's environment, the image's and the one `world start` gave it, without
	// the management listener's: a mode serves nothing, and needs no token.
	Env []string
}

// ShardJournal returns the journal of a shard instance of project and what last ran on it, read
// from the instance's container. The container must be stopped (ErrShardRunning): the shard
// holds its journal while it runs.
func (c *Client) ShardJournal(ctx context.Context, project, instance string) (ShardJournal, error) {
	name := service.WorldShardContainerName(project, instance)

	res, err := c.client.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return ShardJournal{}, fmt.Errorf("container %s: %w", name, ErrNoShardContainer)
		}

		return ShardJournal{}, fmt.Errorf("inspect container %s: %w", name, err)
	}

	return shardJournalFromInspect(project, instance, res.Container)
}

func shardJournalFromInspect(project, instance string, inspect container.InspectResponse) (ShardJournal, error) {
	name := service.WorldShardContainerName(project, instance)

	if s := inspect.State; s != nil && (s.Running || s.Paused || s.Restarting) {
		return ShardJournal{}, fmt.Errorf("container %s: %w", name, ErrShardRunning)
	}

	volume := service.ShardJournalVolumeName(project, instance)
	if inspect.HostConfig == nil || inspect.Config == nil ||
		!slices.Contains(inspect.HostConfig.Binds, volume+":"+service.ShardJournalDir) {
		return ShardJournal{}, fmt.Errorf("container %s: %w", name, ErrNoShardJournal)
	}

	env := slices.DeleteFunc(slices.Clone(inspect.Config.Env), func(kv string) bool {
		return strings.HasPrefix(kv, service.ManagementListenEnvVar+"=") ||
			strings.HasPrefix(kv, service.ManagementTokenEnvVar+"=")
	})

	return ShardJournal{
		Project:   project,
		Instance:  instance,
		Container: name,
		Volume:    volume,
		Image:     inspect.Image,
		ImageName: inspect.Config.Image,
		Env:       env,
	}, nil
}

// shardModeAPI is the part of the Docker API that RunShardMode uses. *client.Client is one; the
// tests put a fake daemon in its place.
type shardModeAPI interface {
	ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerAttach(
		ctx context.Context, containerID string, options client.ContainerAttachOptions,
	) (client.ContainerAttachResult, error)
	ContainerStart(
		ctx context.Context, containerID string, options client.ContainerStartOptions,
	) (client.ContainerStartResult, error)
	ContainerWait(
		ctx context.Context,
		containerID string,
		options client.ContainerWaitOptions,
	) client.ContainerWaitResult
	ContainerRemove(
		ctx context.Context, containerID string, options client.ContainerRemoveOptions,
	) (client.ContainerRemoveResult, error)
}

// RunShardMode runs one mode of a shard's binary on the shard's journal and waits for it: the
// binary of the image that last ran on the journal, under the environment it ran with, in a
// container of its own with the journal's volume, no network and no published port. So a replay
// builds the shard as it was served, and verifies what that build wrote.
//
// What the mode prints goes to stdout as it is printed, and what it writes to standard error to
// stderr. The error is non-nil when the mode did not exit with status 0. The container is
// removed when the mode ends, and also when ctx is cancelled first.
func (c *Client) RunShardMode(
	ctx context.Context, j ShardJournal, stdout, stderr io.Writer, mode string, args ...string,
) error {
	return runShardMode(ctx, c.client, j, stdout, stderr, mode, args...)
}

func runShardMode(
	ctx context.Context, api shardModeAPI, j ShardJournal, stdout, stderr io.Writer, mode string, args ...string,
) (err error) {
	created, err := api.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:        j.Image,
			Cmd:          append([]string{mode}, args...),
			Env:          j.Env,
			Labels:       service.Labels(j.Project, service.RoleReplay, "", j.Instance),
			AttachStdout: true,
			AttachStderr: true,
		},
		HostConfig: &container.HostConfig{
			NetworkMode: container.NetworkMode("none"),
			Binds:       []string{j.Volume + ":" + service.ShardJournalDir},
		},
	})
	if err != nil {
		return fmt.Errorf("create a container of %s to run its %s mode: %w", j.ImageName, mode, err)
	}

	id := created.ID

	var (
		attached     client.ContainerAttachResult
		attachedOpen bool
		copyDone     chan struct{}
	)

	defer func() {
		// Remove the container before draining output so a stalled stdout/stderr writer
		// cannot block cleanup or leak the replay container.
		removeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shardModeRemoveTimeout)
		defer cancel()

		_, removeErr := api.ContainerRemove(removeCtx, id, client.ContainerRemoveOptions{Force: true})
		if removeErr != nil && !cerrdefs.IsNotFound(removeErr) {
			err = errors.Join(err, fmt.Errorf("remove the %s container %s: %w", mode, id, removeErr))
		}

		if attachedOpen {
			attached.Close()
		}

		drainShardModeOutput(copyDone, err == nil && ctx.Err() == nil)
	}()

	// Attached and waited on before it starts, so that neither its first lines nor its exit are
	// missed.
	attached, err = api.ContainerAttach(ctx, id, client.ContainerAttachOptions{
		Stream: true, Stdout: true, Stderr: true,
	})
	if err != nil {
		return fmt.Errorf("attach to the %s container: %w", mode, err)
	}

	attachedOpen = true

	wait := api.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})

	if _, err := api.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start the %s container of %s: %w", mode, j.ImageName, err)
	}

	copyDone = make(chan struct{})

	var copyErr error

	go func() {
		defer close(copyDone)

		_, copyErr = stdcopy.StdCopy(stdout, stderr, attached.Reader)
	}()

	var status int64

	select {
	case exited := <-wait.Result:
		if exited.Error != nil {
			return fmt.Errorf("wait for the %s container: %s", mode, exited.Error.Message)
		}

		status = exited.StatusCode
	case waitErr := <-wait.Error:
		return fmt.Errorf("wait for the %s container: %w", mode, waitErr)
	}

	// The output ends with the container. All of it is the caller's before this returns.
	select {
	case <-copyDone:
		if copyErr != nil {
			return fmt.Errorf("read the output of the %s container: %w", mode, copyErr)
		}
	case <-ctx.Done():
		return fmt.Errorf("read the output of the %s container: %w", mode, ctx.Err())
	}

	if status != 0 {
		return fmt.Errorf("the shard's %s mode exited with status %d", mode, status)
	}

	return nil
}

// drainShardModeOutput waits for stdcopy.StdCopy to exit. On normal completion it joins
// unconditionally so callers reading stdout/stderr buffers never race; on cancellation or error
// it bounds the wait so a blocked stdout/stderr writer cannot hang cleanup.
func drainShardModeOutput(copyDone <-chan struct{}, waitUnbounded bool) {
	if copyDone == nil {
		return
	}

	if waitUnbounded {
		<-copyDone
		return
	}

	timer := time.NewTimer(shardModeCopyDrainTimeout)
	defer timer.Stop()

	select {
	case <-copyDone:
	case <-timer.C:
	}
}
