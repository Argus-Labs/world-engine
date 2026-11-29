package local

import (
	"context"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
	"github.com/argus-labs/world-engine/cli/pkg/worldstatus"
)

// ErrContainerNotFound is what a log stream ends with when LogsOpts.MissingIsError is set.
var ErrContainerNotFound = eris.New("container not found; is the world running?")

// StreamShardLogs tails shards (opts.InstanceNames, else every instance in
// world.toml) into out until ctx ends. Containers that do not exist yet are skipped.
func (r *Runtime) StreamShardLogs(
	ctx context.Context,
	opts worldstatus.LogsOpts,
	out chan<- worldstatus.LogLine,
) error {
	defer close(out)

	instances := r.cfg.WorldToml.Shards

	if len(opts.InstanceNames) > 0 {
		var err error

		instances, err = r.cfg.WorldToml.ResolveInstanceIDs(opts.InstanceNames)
		if err != nil {
			return err
		}
	}

	// Cancelling on the way out stops the sibling streams too, so an early return
	// cannot leave goroutines blocked writing into entries.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if opts.FollowWindow > 0 {
		var stop context.CancelFunc

		ctx, stop = context.WithTimeout(ctx, opts.FollowWindow)
		defer stop()
	}

	entries := make(chan docker.LogEntry, 256)
	errCh := make(chan error, len(instances))
	active := 0

	for _, sh := range instances {
		name := service.CardinalShardContainerName(r.project(), sh.InstanceID)
		active++

		go func(name string) {
			errCh <- r.docker.StreamContainerLogs(ctx, name, int(opts.TailLines), true, entries)
		}(name)
	}

	byContainer := map[string]worldtoml.Shard{}
	for _, sh := range instances {
		byContainer[service.CardinalShardContainerName(r.project(), sh.InstanceID)] = sh
	}

	return pumpLogs(ctx, entries, errCh, active, false, func(e docker.LogEntry) {
		sh := byContainer[e.Container]
		line := worldstatus.LogLine{ShardID: sh.ID, InstanceName: sh.InstanceID, Source: e.Container, Line: e.Line}
		emitLogLine(ctx, out, line, e)
	})
}

// StreamContainerLogs tails one named container (nats, db, a [[service]]) into out.
func (r *Runtime) StreamContainerLogs(
	ctx context.Context,
	name string,
	opts worldstatus.LogsOpts,
	out chan<- worldstatus.LogLine,
) error {
	defer close(out)

	if opts.FollowWindow > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, opts.FollowWindow)
		defer cancel()
	}

	entries := make(chan docker.LogEntry, 256)

	errCh := make(chan error, 1)
	go func() { errCh <- r.docker.StreamContainerLogs(ctx, name, int(opts.TailLines), true, entries) }()
	// Over the TUI a platform container that was never created (a [[service]] added since
	// start) is an empty stream; a one-shot fetch asks for the error instead.
	return pumpLogs(ctx, entries, errCh, 1, opts.MissingIsError, func(e docker.LogEntry) {
		emitLogLine(ctx, out, worldstatus.LogLine{InstanceName: name, Source: name, Line: e.Line}, e)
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
func emitLogLine(ctx context.Context, out chan<- worldstatus.LogLine, line worldstatus.LogLine, e docker.LogEntry) {
	if !e.Timestamp.IsZero() {
		line.Timestamp = e.Timestamp.Format(time.RFC3339Nano)
	}

	select {
	case out <- line:
	case <-ctx.Done():
	}
}
