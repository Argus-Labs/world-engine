package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/internal/telemetry"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// Only the caller that claims a freshly booted server may release it.
const (
	serverBooted uint32 = iota
	serverServing
	serverClosed
)

// Server runs one shard. It owns the world, snapshot writer, session service and tick loop.
// [New] builds the server and [Server.Serve] runs it.
type Server struct {
	opts Options
	log  zerolog.Logger

	dirLock   *dirLock
	meta      meta
	world     *world.World
	catalog   *wire.Catalog
	writer    snapshotWriter
	snapshots *snapshotTracker
	builder   *worldsync.Builder

	// recovery is what boot found in the snapshot directory.
	recovery Recovery
	// poisoned holds link message IDs from halt.json to hand to links on Recovered.
	poisoned []string

	// durableTick is updated monotonically by the snapshot writer goroutine.
	durableTick atomic.Uint64
	writerErrMu sync.Mutex
	writerErr   error

	// memory is what the session service remembers of its clients' commands. Restored from the
	// snapshot at boot, and mutated only on the tick loop goroutine while serving.
	memory *session.Memory
	// nextSpace is the lowest sequence space number not reserved yet: host.json's next_space.
	spaceMu   sync.Mutex
	nextSpace uint64 // Guarded by spaceMu.

	sessions *session.Server
	auth     *session.ArgusAuthenticator
	listener net.Listener
	addr     net.Addr
	server   *http.Server

	// managementServer and managementListener serve the operators' services (debug and link
	// services) on a listener of their own. managementDone closes when managementServer stops.
	managementServer   *http.Server
	managementListener net.Listener
	managementAddr     net.Addr
	managementDone     chan struct{}

	metrics  *metrics
	observer *observer

	lifecycle atomic.Uint32
	health    health

	loop loop
}

// Run boots a shard from opts and factory, serves it until SIGINT or SIGTERM, and shuts it down
// cleanly: sessions drain their final frames, the final snapshot is fsynced, and links are flushed
// and closed. It returns nil after a clean stop, and an error when the shard could not start or
// halted (e.g. a mid-tick panic or snapshot write failure).
func Run(opts Options, factory world.Factory) error {
	return runServer(opts, factory, serveOutput{})
}

func runServer(opts Options, factory world.Factory, out serveOutput) error {
	tel, err := telemetry.New(telemetry.Options{
		ServiceName: serviceName(opts),
		LogOutput:   out.logs,
		SentryTags:  map[string]string{"project": opts.Project, "shard_id": opts.ShardID},
	})
	if err != nil {
		return fmt.Errorf("host: start telemetry: %w", err)
	}

	var finalMetrics metric.Registration

	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_ = tel.Shutdown(ctx)

		if finalMetrics != nil {
			_ = finalMetrics.Unregister()
		}
	}()

	opts.Log = tel.GetLogger("host")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	h, err := New(opts, factory)
	if err != nil {
		opts.Log.Error().Err(err).Msg("the shard did not start")
		tel.CaptureException(ctx, err)

		return fmt.Errorf("%w: %w", errUsage, err)
	}

	// The process owns the final OTLP collection. Keep observers registered through that flush.
	// Embedded servers and caller-provided meters still unregister when Serve returns.
	if opts.MeterProvider == nil {
		finalMetrics, h.metrics.registration = h.metrics.registration, nil
	}

	if err := h.serve(ctx, out); err != nil {
		opts.Log.Error().Err(err).Msg("the shard stopped")
		tel.CaptureException(context.Background(), err)

		return err
	}

	return nil
}

func serviceName(opts Options) string {
	if opts.Project == "" && opts.ShardID == "" {
		return "world"
	}

	return "world." + opts.Project + "." + opts.ShardID
}

// New boots a shard: it locks the snapshot directory, constructs the world from factory, binds the
// wire schema strictly against Lock and Codecs, restores the latest valid snapshot and checks
// halt.json, starts the async snapshot writer, and binds the listeners. Nothing ticks and nothing
// is served until Serve.
//
// Close a host that is never served.
func New(opts Options, factory world.Factory) (*Server, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}

	h := &Server{opts: opts, log: opts.Log}
	h.loop.requests = make(chan func())
	h.loop.stopped = make(chan struct{})
	h.loop.wake = make(chan struct{}, 1)

	if err := h.boot(factory); err != nil {
		return nil, errors.Join(err, h.release())
	}

	return h, nil
}

// Addr returns the address the shard listens on, which is how a caller that asked for port 0
// learns the port.
func (h *Server) Addr() net.Addr {
	return h.addr
}

// Catalog returns the shard's bound wire catalog. It is immutable.
func (h *Server) Catalog() *wire.Catalog {
	return h.catalog
}

// SessionStats returns the session service's counters since this start.
func (h *Server) SessionStats() session.Stats {
	return h.sessions.Stats()
}

// Goodbyes returns what became of the goodbyes the session service said since this start.
func (h *Server) Goodbyes() session.GoodbyeStats {
	return h.sessions.Goodbyes()
}

// StreamEpoch returns the stream epoch of this start.
func (h *Server) StreamEpoch() uint64 {
	return h.meta.StreamEpoch
}

// History returns the name of this snapshot directory's durable history.
func (h *Server) History() uint64 {
	return h.meta.History
}

// Recovery returns what boot found in the snapshot directory.
func (h *Server) Recovery() Recovery {
	return h.recovery
}

// Serve serves the shard and ticks it until ctx ends, then shuts it down cleanly. It returns nil
// after a clean stop, or the error that halted the shard (such as *world.PanicError,
// snapshot.ErrWriterFailed, or a link recovery error). A host is served once.
func (h *Server) Serve(ctx context.Context) error {
	return h.serve(ctx, serveOutput{})
}

func (h *Server) serve(ctx context.Context, out serveOutput) error {
	if !h.lifecycle.CompareAndSwap(serverBooted, serverServing) {
		if h.lifecycle.Load() == serverClosed {
			return errors.New("host: the shard is closed")
		}

		return errors.New("host: the shard is already served")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	h.health.start, h.health.done = time.Now(), ctx.Done()

	httpSrv, httpLn := h.server, h.listener
	serverDone := make(chan error, 1)

	go func() { serverDone <- httpSrv.Serve(httpLn) }()

	h.serveManagement()

	loopDone := make(chan error, 1)

	first := make(chan struct{})
	go func() { loopDone <- h.run(ctx, first) }()

	waitServer := serverDone

	var err error

	for {
		select {
		case <-first:
			// Output belongs to the serving goroutine so a slow pipe never blocks ticks.
			first = nil

			if ctx.Err() != nil {
				continue
			}

			if err = h.announce(out); err == nil {
				continue
			}

			cancel()

			err = errors.Join(err, <-loopDone)
		case err = <-loopDone:
		case serverErr := <-serverDone:
			waitServer = nil

			cancel()

			err = errors.Join(fmt.Errorf("host: the HTTP server stopped: %w", serverErr), <-loopDone)
		}

		break
	}

	if err != nil {
		h.log.Error().Err(err).Msg("the tick loop stopped")
	}

	halted := err != nil || h.loop.failed != nil || h.world.Halted() != nil

	return errors.Join(err, h.shutdown(halted, waitServer))
}

func (h *Server) announce(out serveOutput) error {
	if out.ready != nil {
		if err := h.reportReady(out); err != nil {
			return err
		}
	}

	line := h.log.Info().Str("address", h.Addr().String())
	if management := h.ManagementAddr(); management != nil {
		line.Str("management_address", management.String())
	}

	line.Int("tick_rate", h.opts.TickRate).Uint64("tick", uint64(h.recovery.Tick)).Msg("the shard is serving")

	return nil
}

// shutdown executes the graceful shutdown order once the tick loop goroutine has exited:
//  1. Stop session intake, drain final client frames, send GOODBYE_REASON_STOPPING, close HTTP
//     and management servers.
//  2. On clean shutdown (not halted): synchronously encode the final snapshot (including latest
//     session.Memory) and submit + Close the snapshot writer to fsync it to disk. On a halt, do
//     NOT write a shutdown snapshot.
//  3. On clean shutdown: notify links Durable(finalTick) and Flush them within the shutdown budget.
//  4. Close all recovered links, call sim.Close(), and release listeners/lock/telemetry.
func (h *Server) shutdown(halted bool, serverDone <-chan error) error {
	budget := h.opts.shutdownBudget()

	drain, cancelDrain := context.WithTimeout(context.Background(), budget.drain)
	defer cancelDrain()

	sessionsCtx, cancelSessions := context.WithTimeout(drain, budget.drain-budget.teardown)
	defer cancelSessions()

	var errs []error

	// Step 1: stop management server and sessions (stops intake, drains final frames, sends
	// GOODBYE_REASON_STOPPING). Keep h.server serving /livez (200) and /readyz (503) while the
	// final snapshot and link teardown complete.
	managementStopped := h.stopManagement(budget.teardown)

	if err := h.sessions.ShutdownWithGrace(sessionsCtx, budget.teardownGrace); err != nil {
		errs = append(errs, err)
	}

	finalTick := h.world.TickNum()
	recoveredLinks := h.opts.Links[:h.loop.recovered]

	// Steps 2 & 3: on clean shutdown, flush the final snapshot, report durability, and flush links.
	// On a halt, stop any writer without writing a shutdown snapshot.
	if halted {
		h.stopHaltedWriter()
	} else {
		flushBudget := min(budget.persist/2, 2*time.Second)

		flushCtx, cancelFlush := context.WithTimeout(context.Background(), flushBudget)
		errs = append(errs, h.persistCleanShutdown(flushCtx, finalTick, recoveredLinks)...)

		cancelFlush()
	}

	// Step 4: close recovered links with their own budget (independent of any flush timeout),
	// shut down the HTTP server, then close world & release resources.
	closeCtx, cancelClose := context.WithTimeout(context.Background(), budget.persist)
	defer cancelClose()

	for i, link := range recoveredLinks {
		if err := link.Close(closeCtx); err != nil {
			errs = append(errs, fmt.Errorf("host: close link %d: %w", i, err))
		}
	}

	serverCtx, cancelServer := context.WithTimeout(context.Background(), min(budget.teardown, time.Second))
	defer cancelServer()

	if err := h.server.Shutdown(serverCtx); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			// Sessions, snapshots, and links are already drained and closed. Go's net/http
			// keeps freshly accepted StateNew connections open for 5s before treating them
			// as idle, so force-closing them after the brief probe grace is clean.
			if closeErr := h.server.Close(); closeErr != nil {
				errs = append(errs, fmt.Errorf("host: close the HTTP server: %w", closeErr))
			}
		} else {
			errs = append(errs, fmt.Errorf("host: shut the HTTP server down: %w", err), h.server.Close())
		}
	}

	if serverDone != nil {
		if err := <-serverDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, fmt.Errorf("host: the HTTP server stopped: %w", err))
		}
	}

	managementStopped()

	errs = append(errs, h.release())

	if err := errors.Join(errs...); err != nil {
		return err
	}

	if !halted {
		h.log.Info().Uint64("tick", uint64(finalTick)).Msg("the shard stopped cleanly")
	}

	return nil
}

func (h *Server) persistCleanShutdown(
	ctx context.Context, finalTick world.TickNum, recoveredLinks []Link,
) []error {
	var errs []error

	if finalTick > 0 && finalTick > h.loop.lastSubmitted {
		if err := h.submitSnapshot(context.Background(), finalTick); err != nil {
			errs = append(errs, err)
		}
	}

	if h.writer != nil {
		if err := h.writer.Close(); err != nil {
			errs = append(errs, fmt.Errorf("host: flush final snapshot: %w", err))
		}

		h.writer = nil
	}

	if durable := world.TickNum(h.durableTick.Load()); durable > h.loop.durable {
		h.loop.durable = durable
		for _, link := range recoveredLinks {
			link.Durable(durable)
		}
	}

	if finalTick >= h.loop.durable {
		h.metrics.lagTicks.Store(int64(finalTick - h.loop.durable)) //nolint:gosec // a small difference
	}

	for i, link := range recoveredLinks {
		if err := link.Flush(ctx); err != nil {
			// The final snapshot is already durable on disk, so a flush timeout (for example when
			// the broker or a peer stream is unreachable) loses nothing: unsent durable posts stay
			// in the snapshot's outbox and unacked arrivals are redelivered and deduplicated on
			// next boot.
			if errors.Is(err, context.DeadlineExceeded) {
				h.log.Warn().Err(err).Int("link", i).
					Msg("link flush timed out during shutdown; durable outbox messages remain in the snapshot")

				continue
			}

			errs = append(errs, fmt.Errorf("host: flush link %d: %w", i, err))
		}
	}

	return errs
}

func (h *Server) stopHaltedWriter() {
	if h.writer == nil {
		return
	}

	_ = h.writer.Close()
	h.writer = nil
}

// Close releases what a host that was booted and never served holds. Serve does the same when it
// returns.
func (h *Server) Close() error {
	if !h.lifecycle.CompareAndSwap(serverBooted, serverClosed) {
		if h.lifecycle.Load() == serverClosed {
			return nil
		}

		return errors.New("host: the shard is served: end Serve's context instead")
	}

	return h.release()
}

// release gives up everything boot acquired and shutdown has not already closed.
func (h *Server) release() error {
	h.lifecycle.Store(serverClosed)

	var errs []error

	if h.listener != nil {
		if err := h.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}

		h.listener = nil
	}

	if h.managementListener != nil {
		if err := h.managementListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}

		h.managementListener = nil
	}

	if h.auth != nil {
		h.auth.Close()
		h.auth = nil
	}

	if h.metrics != nil {
		h.metrics.close()
	}

	if h.writer != nil {
		if err := h.writer.Close(); err != nil {
			errs = append(errs, err)
		}

		h.writer = nil
	}

	if h.world != nil {
		if err := h.world.Close(); err != nil {
			errs = append(errs, err)
		}

		h.world = nil
	}

	if h.dirLock != nil {
		if err := h.dirLock.Close(); err != nil {
			errs = append(errs, err)
		}

		h.dirLock = nil
	}

	return errors.Join(errs...)
}
