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
	"github.com/argus-labs/world-engine/world/journal"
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

// Server runs one shard. It owns the world, journal, session service and tick loop.
// [New] builds the server and [Server.Serve] runs it.
type Server struct {
	opts Options
	log  zerolog.Logger

	meta    meta
	world   *world.World
	catalog *wire.Catalog
	journal *journal.Journal
	driver  *journal.Driver
	builder *worldsync.Builder
	// storage is the journal's storage until the journal is opened on it.
	storage journal.Storage
	// recovery is what the journal found at boot.
	recovery journal.Recovery
	// simVersion is the simulation version the journal records for this binary.
	simVersion [32]byte

	// memory is what the session service remembers of its clients' commands. The journal's
	// recovery rebuilds it, and from then on it is the session service's: only the tick loop's
	// goroutine touches it.
	memory *session.Memory
	// nextSpace is the lowest sequence space number not reserved yet: host.json's next_space.
	spaceMu   sync.Mutex
	nextSpace uint64 // Guarded by spaceMu.

	sessions *session.Server
	auth     *session.ArgusAuthenticator
	listener net.Listener
	server   *http.Server

	// managementServer and managementListener serve the operators' services, such as the debug
	// service, on a listener of their own. managementDone closes when managementServer has stopped
	// serving.
	managementServer   *http.Server
	managementListener net.Listener
	managementDone     chan struct{}

	metrics  *metrics
	observer *observer

	// hasDebugModule is set when the shard's manifest includes DebugModule.
	hasDebugModule bool

	lifecycle atomic.Uint32
	health    health

	loop loop
}

// Run boots a shard from opts and the game's modules, serves it until the process is told to stop
// with SIGINT or SIGTERM, and shuts it down cleanly: the sessions get their last frames, the
// journal its last snapshot. It returns nil after a clean stop, and an error when the shard could
// not start or stopped by itself, which a shard that halted on a tick that aborted twice does.
func Run(opts Options, mods ...world.ModuleDef) error {
	return runServer(opts, mods, serveOutput{})
}

func runServer(opts Options, mods []world.ModuleDef, out serveOutput) error {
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

	h, err := New(opts, mods...)
	if err != nil {
		opts.Log.Error().Err(err).Msg("the shard did not start")
		tel.CaptureException(ctx, err)

		return fmt.Errorf("%w: %w", errUsage, err)
	}

	// The process owns the final OTLP collection. Keep the session and
	// journal observers registered through that flush. Embedded servers
	// and caller-provided meters still unregister when Serve returns.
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

// ErrJournalInUse is returned by New for a journal directory that another host has open, in this
// process or in another. It wraps journal.ErrLocked.
var ErrJournalInUse = errors.New("host: the journal directory is in use by another host")

// New boots a shard: it takes the journal directory, builds the world from the modules, checks
// the shard's schema against the game's wire lock, opens the journal and recovers the shard from
// it, and binds the listener. Nothing ticks and nothing is served until Serve.
//
// Close a host that is never served.
func New(opts Options, mods ...world.ModuleDef) (*Server, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}

	h := &Server{opts: opts, log: opts.Log}
	h.loop.requests = make(chan func())
	h.loop.stopped = make(chan struct{})
	h.loop.wake = make(chan struct{}, 1)

	if err := h.boot(mods); err != nil {
		return nil, errors.Join(err, h.release())
	}

	return h, nil
}

// Addr returns the address the shard listens on, which is how a caller that asked for port 0
// learns the port.
func (h *Server) Addr() net.Addr {
	return h.listener.Addr()
}

// Catalog returns the shard's bound wire catalog. It is immutable.
func (h *Server) Catalog() *wire.Catalog {
	return h.catalog
}

// SessionStats returns the session service's counters since this start.
func (h *Server) SessionStats() session.Stats {
	return h.sessions.Stats()
}

// Goodbyes returns what became of the goodbyes the session service said since this start: see
// session.GoodbyeStats.
func (h *Server) Goodbyes() session.GoodbyeStats {
	return h.sessions.Goodbyes()
}

// StreamEpoch returns the stream epoch of this start.
func (h *Server) StreamEpoch() uint64 {
	return h.meta.StreamEpoch
}

// History returns the name of the journal's history: see Link.
func (h *Server) History() uint64 {
	return h.meta.History
}

// Recovery returns what the journal found when the shard was booted.
func (h *Server) Recovery() journal.Recovery {
	return h.recovery
}

// SimVersion returns the simulation version the journal records for this binary: Options.SimVersion,
// or the one derived from the executable.
func (h *Server) SimVersion() [32]byte {
	return h.simVersion
}

// Serve serves the shard and ticks it until ctx ends, then shuts it down cleanly. It returns nil
// after a clean stop. It returns the error that stopped the shard otherwise: a tick that aborted
// twice, which matches world.ErrShardHalted, a journal that failed, a link that could not
// recover. A host is served once.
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
	serverDone := make(chan error, 1)

	go func() { serverDone <- h.server.Serve(h.listener) }()

	h.serveManagement()

	loopDone := make(chan error, 1)

	first := make(chan struct{})
	go func() { loopDone <- h.run(ctx, first) }()

	var err error

	for {
		select {
		case <-first:
			// Output belongs to the serving goroutine. A slow log or pipe
			// must never hold the simulation between two ticks.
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
			// Nothing has closed the HTTP server yet.
			cancel()

			err = errors.Join(fmt.Errorf("host: the HTTP server stopped: %w", serverErr), <-loopDone)
		}

		break
	}

	if err != nil {
		h.log.Error().Err(err).Msg("the tick loop stopped")
	}

	return errors.Join(err, h.shutdown())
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

// shutdown ends the sessions, the server and the journal, once the tick loop has stopped.
//
// Options.ShutdownTimeout is split so that no step can spend another's time: see
// shutdownBudget.
func (h *Server) shutdown() error {
	budget := h.opts.shutdownBudget()

	// The sessions and the HTTP server share the drain. The sessions are cut off a teardown
	// before its end, which leaves the server time to close their connections.
	drain, cancelDrain := context.WithTimeout(context.Background(), budget.drain)
	defer cancelDrain()

	sessions, cancelSessions := context.WithTimeout(drain, budget.drain-budget.teardown)
	defer cancelSessions()

	var errs []error

	// The operators' services have nothing left to do once the loop has stopped. The management
	// listener stops beside the rest, within a teardown, and takes none of the sessions' time.
	managementStopped := h.stopManagement(budget.teardown)

	// The sessions first: each gets the frames still queued for it, and then the end of its
	// stream. The server can only shut down once they are gone.
	if err := h.sessions.Shutdown(sessions); err != nil {
		errs = append(errs, err)
	}

	// Keep a brief grace window for closing HTTP connections even when session teardown
	// consumed the drain budget under a short ShutdownTimeout.
	httpCtx := drain
	if drain.Err() != nil {
		var cancelHTTP context.CancelFunc

		httpCtx, cancelHTTP = context.WithTimeout(context.Background(), min(budget.teardown, time.Second))
		defer cancelHTTP()
	}

	if err := h.server.Shutdown(httpCtx); err != nil {
		errs = append(errs, fmt.Errorf("host: shut the HTTP server down: %w", err), h.server.Close())
	}

	// The last snapshot, so that the next start has nothing to replay. Its context starts now:
	// however long the drain took, the journal has the whole of its own budget.
	closing, cancelClosing := context.WithTimeout(context.Background(), budget.journal)
	defer cancelClosing()

	if err := h.driver.Close(closing); err != nil && !errors.Is(err, world.ErrShardHalted) {
		errs = append(errs, fmt.Errorf("host: close the journal: %w", err))
	}

	h.driver, h.journal = nil, nil

	managementStopped()

	errs = append(errs, h.release())

	if err := errors.Join(errs...); err != nil {
		return err
	}

	h.log.Info().Uint64("tick", uint64(h.world.TickNum())).Msg("the shard stopped cleanly")

	return nil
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
		// Closing a listener the server has already closed is the usual case after Serve.
		if err := h.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}

	if h.managementListener != nil {
		if err := h.managementListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}

	if h.auth != nil {
		h.auth.Close()
	}

	if h.metrics != nil {
		h.metrics.close()
	}

	if h.journal != nil {
		ctx, cancel := context.WithTimeout(context.Background(), h.opts.ShutdownTimeout)
		errs = append(errs, h.journal.Close(ctx))

		cancel()
	}

	if h.storage != nil {
		errs = append(errs, h.storage.Close())
	}

	return errors.Join(errs...)
}
