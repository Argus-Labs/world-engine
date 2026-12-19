// Package server runs a Slim v4 shard binary (world.Main) with WebSocket sessions on --addr
// (plus unconditional /livez and /readyz), plain HTTP/JSON /debug/*, /schema, and /metrics on
// --admin-addr, a typed HostLink seam for platform hosts, and opt-in whole-state snapshots.
package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/rs/zerolog"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

// ErrHalted is returned by [Server.Serve] when a tick panics under crash-only halt policy.
var ErrHalted = errors.New("server: shard halted after mid-tick panic")

// HostLink connects a platform host (such as Rampage's platformhost) to the shard's tick loop.
// Every method runs on the tick-loop goroutine (or sequentially during boot/shutdown).
type HostLink interface {
	// Recovered runs once after boot or snapshot restore, before tick 1.
	Recovered(restoredTick world.TickNum) error
	// Admit appends host/platform inputs (world.NewInput[T]) for the next tick.
	// Every admitted input is unconditionally delivered to that tick.
	Admit(dst []world.InputItem) []world.InputItem
	// Committed runs right after each tick commits; the link inspects plain Go state directly on g.
	Committed(res *world.TickResult)
	// Close tears down platform connections after final snapshot and Durable notification.
	Close(ctx context.Context) error
}

// DurableHostLink is an optional [HostLink] extension notified monotonically whenever an opt-in
// snapshot finishes fsyncing to disk (on the snapshot interval and on clean shutdown).
type DurableHostLink interface {
	HostLink
	Durable(through world.TickNum)
}

// Options configures a [Server].
type Options struct {
	Addr             string
	AdminAddr        string
	TickRate         int
	SnapshotDir      string
	SnapshotInterval time.Duration
	BuildStamp       string
	SchemaJSON       []byte
	DevMode          bool
	Auth             session.Authenticator
	SessionOptions   session.Options
	CheckOrigin      func(*http.Request) bool
	Log              zerolog.Logger

	factory       world.Factory
	hostLinkFn    func(world.Game) HostLink
	pendingSetups []func() ([]Option, error)
}

// Option mutates [Options].
type Option func(*Options)

// WithAddr sets the public listener address (/ws, /livez, /readyz). Default ":8080".
func WithAddr(addr string) Option { return func(o *Options) { o.Addr = addr } }

// WithAdminAddr sets the private admin listener address (/debug/*, /schema, /metrics).
// Default "127.0.0.1:8081" in dev mode, ":8081" otherwise.
func WithAdminAddr(addr string) Option { return func(o *Options) { o.AdminAddr = addr } }

// WithTickRate sets the simulation tick rate in Hz. Default 20.
func WithTickRate(hz int) Option { return func(o *Options) { o.TickRate = hz } }

// WithSnapshotDir enables opt-in whole-state snapshots into dir (only when Game implements Snapshotter).
func WithSnapshotDir(dir string) Option { return func(o *Options) { o.SnapshotDir = dir } }

// WithSnapshotInterval sets how often snapshots are written when enabled. Default 30s.
func WithSnapshotInterval(d time.Duration) Option {
	return func(o *Options) { o.SnapshotInterval = d }
}

// WithBuildStamp sets the build stamp embedded in snapshots. Mismatched stamps discard on restore.
func WithBuildStamp(stamp string) Option { return func(o *Options) { o.BuildStamp = stamp } }

// WithSchemaJSON attaches checked-in schema.json bytes so AcceptedHashes and SchemaRevision are
// preserved for bidirectional client handshakes and FleetHeartbeat advertising.
func WithSchemaJSON(data []byte) Option { return func(o *Options) { o.SchemaJSON = data } }

// WithDevMode enables dev-mode defaults (DevAuthenticator, 127.0.0.1:8081 admin bind).
func WithDevMode(dev bool) Option { return func(o *Options) { o.DevMode = dev } }

// WithAuth configures a custom [session.Authenticator].
func WithAuth(auth session.Authenticator) Option { return func(o *Options) { o.Auth = auth } }

// WithSessionOptions overrides WebSocket session limits (LoadGrace, LagLimit, SendBufferBytes, etc.).
func WithSessionOptions(so session.Options) Option { return func(o *Options) { o.SessionOptions = so } }

// WithLogger sets the server's structured logger.
func WithLogger(log zerolog.Logger) Option { return func(o *Options) { o.Log = log } }

// WithHostLink binds a typed [HostLink] factory constructed directly from the shard's Game instance.
func WithHostLink[G world.Game](fn func(g G) HostLink) Option {
	return func(o *Options) {
		if fn == nil {
			o.hostLinkFn = nil
			return
		}

		o.hostLinkFn = func(g world.Game) HostLink {
			typed, ok := g.(G)
			if !ok {
				panic("server: WithHostLink game type does not match factory")
			}

			return fn(typed)
		}
	}
}

// WithSetup registers a lazy boot callback invoked only during normal server startup (never during
// --dump-schema). The returned options are applied in place where WithSetup appears, so subsequent
// options and CLI flags still override defaults produced by fn. Any error returned by fn aborts
// startup and is returned by [New], [RunArgs], and [Main].
func WithSetup(fn func() ([]Option, error)) Option {
	return func(o *Options) {
		if fn != nil {
			o.pendingSetups = append(o.pendingSetups, fn)
		}
	}
}

// WithFactory overrides the game factory passed to [Main], [RunArgs], or [New] when starting the
// server. Returning WithFactory from [WithSetup] lets --dump-schema use a lightweight schema-only
// factory while normal startup constructs the game with resolved config and loaded assets.
func WithFactory[G world.Game](factory func(reg *world.Registry) G) Option {
	return func(o *Options) {
		if factory == nil {
			o.factory = nil
			return
		}

		o.factory = world.MakeFactory(factory)
	}
}
