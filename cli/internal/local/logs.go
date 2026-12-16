package local

import (
	"context"
	"errors"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/status"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// ErrContainerNotFound is what a log stream ends with when LogsOpts.MissingIsError is set.
var ErrContainerNotFound = errors.New("container not found; is the world running?")

// logStreamer is the subset of *docker.Client needed to stream container logs.
type logStreamer interface {
	StreamContainerLogs(ctx context.Context, name string, tail int, follow bool, out chan<- docker.LogEntry) error
}

// StreamShardLogs tails shards (opts.InstanceNames, else every instance in
// world.toml) into out. Follow keeps streaming until ctx ends.
func (r *Runtime) StreamShardLogs(
	ctx context.Context,
	opts status.LogsOpts,
	out chan<- status.LogLine,
) error {
	instances := r.cfg.WorldToml.Shards

	if len(opts.InstanceNames) > 0 {
		var err error

		instances, err = r.cfg.WorldToml.ResolveInstanceIDs(opts.InstanceNames)
		if err != nil {
			close(out)
			return err
		}
	}

	return streamShardLogs(ctx, r.docker, r.project(), instances, opts, out)
}

func streamShardLogs(
	ctx context.Context,
	streamer logStreamer,
	project string,
	instances []worldtoml.Shard,
	opts status.LogsOpts,
	out chan<- status.LogLine,
) error {
	defer close(out)

	// Cancelling and joining every producer goroutine on the way out ensures an
	// early error return cannot leak sibling streams or race after close(out).
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	defer func() {
		cancel()
		wg.Wait()
	}()

	entries := make(chan docker.LogEntry, 256)
	errCh := make(chan error, len(instances))
	byContainer := make(map[string]worldtoml.Shard, len(instances))

	for _, sh := range instances {
		name := service.WorldShardContainerName(project, sh.InstanceID)
		byContainer[name] = sh

		wg.Go(func() {
			errCh <- streamer.StreamContainerLogs(ctx, name, int(opts.TailLines), opts.Follow, entries)
		})
	}

	return pumpLogs(ctx, entries, errCh, len(instances), opts.MissingIsError, func(e docker.LogEntry) {
		sh := byContainer[e.Container]
		line := status.LogLine{ShardID: sh.ID, InstanceName: sh.InstanceID, Source: e.Container, Line: e.Line}
		emitLogLine(ctx, out, line, e)
	})
}

// StreamContainerLogs tails one named container (nats, db, a [[service]]) into out.
func (r *Runtime) StreamContainerLogs(
	ctx context.Context,
	name string,
	opts status.LogsOpts,
	out chan<- status.LogLine,
) error {
	return streamContainerLogs(ctx, r.docker, name, opts, out)
}

func streamContainerLogs(
	ctx context.Context,
	streamer logStreamer,
	name string,
	opts status.LogsOpts,
	out chan<- status.LogLine,
) error {
	defer close(out)

	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	defer func() {
		cancel()
		wg.Wait()
	}()

	entries := make(chan docker.LogEntry, 256)
	errCh := make(chan error, 1)

	wg.Go(func() {
		errCh <- streamer.StreamContainerLogs(ctx, name, int(opts.TailLines), opts.Follow, entries)
	})

	// Over the TUI a platform container that was never created (a [[service]] added since
	// start) is an empty stream; a one-shot fetch asks for the error instead.
	return pumpLogs(ctx, entries, errCh, 1, opts.MissingIsError, func(e docker.LogEntry) {
		emitLogLine(ctx, out, status.LogLine{InstanceName: name, Source: name, Line: e.Line}, e)
	})
}

// pumpLogs forwards entries to emit until every one of the active producers has reported
// on errCh, then drains what they left buffered. A producer pushes its tail into entries
// and returns at once, so errCh and entries are often ready together and a select alone
// would drop the end of the log — where the panic is. Once every producer has returned
// nothing writes to entries, so the drain is complete. A producer's error ends the pump
// early unless the context is already over. A missing container is an empty stream,
// or ErrContainerNotFound when missingIsError.
func pumpLogs(
	ctx context.Context,
	entries <-chan docker.LogEntry,
	errCh <-chan error,
	active int,
	missingIsError bool,
	emit func(docker.LogEntry),
) error {
	for active > 0 {
		select {
		case e := <-entries:
			emit(e)
		case err := <-errCh:
			active--

			if err == nil {
				continue
			}

			if cerrdefs.IsNotFound(err) {
				if missingIsError {
					return ErrContainerNotFound
				}

				continue
			}

			if ctx.Err() != nil {
				continue
			}

			return err
		}
	}

	for {
		select {
		case e := <-entries:
			emit(e)
		default:
			return nil
		}
	}
}

// emitLogLine sends line, stamped from e, unless ctx is over.
func emitLogLine(ctx context.Context, out chan<- status.LogLine, line status.LogLine, e docker.LogEntry) {
	if !e.Timestamp.IsZero() {
		line.Timestamp = e.Timestamp.Format(time.RFC3339Nano)
	}

	select {
	case out <- line:
	case <-ctx.Done():
	}
}
