package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"

	json "github.com/goccy/go-json"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/snapshot"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

const (
	defaultAddr             = ":8080"
	defaultDevAdminAddr     = "127.0.0.1:8081"
	defaultProdAdminAddr    = ":8081"
	defaultSnapshotInterval = 30 * time.Second
	defaultShutdownBudget   = 5 * time.Second
	maxDebugBodyBytes       = 1 << 20
)

// Server hosts one Slim v4 shard with public WebSocket + health probes and a private admin API.
type Server struct {
	opts       Options
	w          *world.World
	schema     *msgpack.Schema
	schemaJSON []byte
	builder    *worldsync.Builder
	sessions   *session.Server
	hostLink   HostLink
	snapWriter *snapshot.Writer
	startedAt  time.Time

	publicLn   net.Listener
	adminLn    net.Listener
	publicSrv  *http.Server
	adminSrv   *http.Server
	ready      atomic.Bool
	ticksTotal atomic.Uint64
	lastTickNs atomic.Int64

	debugStateReq chan chan map[string]any
	debugCmdReq   chan debugCmdCall
}

type debugCmdCall struct {
	item  world.InputItem
	reply chan world.Reply
}

// New boots a Slim v4 [Server] from factory and opts. Call [Server.Serve] to run the tick loop
// and HTTP listeners, or [Server.Close] to release listeners without serving.
func New(factory world.Factory, opts ...Option) (*Server, error) {
	cfg := applyDefaults(opts)

	w, err := world.New(factory, world.Options{
		TickRate: cfg.TickRate,
		Logger:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		return nil, fmt.Errorf("server: create world: %w", err)
	}

	schema, schemaJSON, err := resolveSchema(w.Schema(), cfg.SchemaJSON)
	if err != nil {
		_ = w.Close()
		return nil, err
	}

	restoreIfEnabled(w, cfg)

	var hostLink HostLink
	if cfg.hostLinkFn != nil {
		hostLink = cfg.hostLinkFn(w.Game())
		if hostLink != nil {
			if err := hostLink.Recovered(w.TickNum()); err != nil {
				_ = w.Close()
				return nil, fmt.Errorf("server: hostLink.Recovered: %w", err)
			}
		}
	}

	builder := worldsync.NewBuilder(w)
	sessOpts := cfg.SessionOptions
	sessOpts.Auth = cfg.Auth
	sessOpts.Schema = schema
	sessOpts.TickRateHz = uint32(w.TickRate()) //nolint:gosec // G115: positive tick rate fits uint32
	sessOpts.Log = cfg.Log

	if cfg.CheckOrigin != nil {
		sessOpts.CheckOrigin = cfg.CheckOrigin
	}

	sessSrv := session.NewServer(w, builder, sessOpts)

	s := &Server{
		opts:          cfg,
		w:             w,
		schema:        schema,
		schemaJSON:    schemaJSON,
		builder:       builder,
		sessions:      sessSrv,
		hostLink:      hostLink,
		startedAt:     time.Now(),
		debugStateReq: make(chan chan map[string]any, 4),
		debugCmdReq:   make(chan debugCmdCall, 16),
	}

	if w.HasSnapshotter() && cfg.SnapshotDir != "" {
		var onDurable func(world.TickNum)
		if dl, ok := hostLink.(DurableHostLink); ok {
			onDurable = dl.Durable
		}

		s.snapWriter = snapshot.NewWriter(cfg.SnapshotDir, onDurable)
	}

	if err := s.bindListeners(); err != nil {
		_ = s.Close()
		return nil, err
	}

	return s, nil
}

func applyDefaults(opts []Option) Options {
	var cfg Options

	for _, fn := range opts {
		if fn != nil {
			fn(&cfg)
		}
	}

	if cfg.Addr == "" {
		cfg.Addr = defaultAddr
	}

	if cfg.AdminAddr == "" {
		if cfg.DevMode {
			cfg.AdminAddr = defaultDevAdminAddr
		} else {
			cfg.AdminAddr = defaultProdAdminAddr
		}
	}

	if cfg.SnapshotInterval <= 0 {
		cfg.SnapshotInterval = defaultSnapshotInterval
	}

	if cfg.Auth == nil {
		cfg.Auth = session.DevAuthenticator{}
	}

	return cfg
}

func resolveSchema(runtimeSchema *msgpack.Schema, checkedIn []byte) (*msgpack.Schema, []byte, error) {
	schema := runtimeSchema

	if len(checkedIn) > 0 {
		prev, err := msgpack.ParseSchema(checkedIn)
		if err != nil {
			return nil, nil, fmt.Errorf("server: parse schema.json: %w", err)
		}

		merged, err := msgpack.CheckCompatibility(prev, runtimeSchema, false)
		if err != nil {
			return nil, nil, fmt.Errorf("server: schema incompatible with checked-in schema.json: %w", err)
		}

		schema = merged
	}

	raw, err := schema.MarshalJSONIndent()
	if err != nil {
		return nil, nil, err
	}

	return schema, raw, nil
}

func restoreIfEnabled(w *world.World, cfg Options) {
	if !w.HasSnapshotter() || cfg.SnapshotDir == "" {
		return
	}

	restored, err := snapshot.LoadLatest(cfg.SnapshotDir, w, cfg.BuildStamp)
	if err != nil {
		cfg.Log.Warn().Err(err).Msg("corrupt snapshot found; booting fresh")
		_ = snapshot.Quarantine(cfg.SnapshotDir)

		return
	}

	if restored {
		cfg.Log.Info().Uint64("tick", uint64(w.TickNum())).Msg("restored snapshot")
	} else {
		cfg.Log.Info().Msg("no matching snapshot found; starting fresh")
	}
}

// World returns the underlying [*world.World].
func (s *Server) World() *world.World { return s.w }

// Schema returns the server's active [*msgpack.Schema].
func (s *Server) Schema() *msgpack.Schema { return s.schema }

// SchemaHash returns the server's current public wire schema hash.
func (s *Server) SchemaHash() string { return s.schema.SchemaHash }

// AcceptedHashes returns all schema hashes this shard accepts (current hash plus ancestors)
// for advertising in platform heartbeats (e.g. Rampage FleetHeartbeat).
func (s *Server) AcceptedHashes() []string {
	out := make([]string, 0, 1+len(s.schema.AcceptedHashes))
	out = append(out, s.schema.SchemaHash)
	out = append(out, s.schema.AcceptedHashes...)

	return out
}

// Addr returns the bound public listener address (e.g. "127.0.0.1:41234").
func (s *Server) Addr() string {
	if s.publicLn == nil {
		return ""
	}

	return s.publicLn.Addr().String()
}

// AdminAddr returns the bound private admin listener address.
func (s *Server) AdminAddr() string {
	if s.adminLn == nil {
		return ""
	}

	return s.adminLn.Addr().String()
}

func (s *Server) bindListeners() error {
	lc := net.ListenConfig{}

	pubLn, err := lc.Listen(context.Background(), "tcp", s.opts.Addr)
	if err != nil {
		return fmt.Errorf("server: listen %s: %w", s.opts.Addr, err)
	}

	s.publicLn = pubLn

	admLn, err := lc.Listen(context.Background(), "tcp", s.opts.AdminAddr)
	if err != nil {
		return fmt.Errorf("server: listen admin %s: %w", s.opts.AdminAddr, err)
	}

	s.adminLn = admLn

	pubMux := http.NewServeMux()
	pubMux.Handle("/ws", s.sessions)
	pubMux.HandleFunc("/livez", s.handleLivez)
	pubMux.HandleFunc("/readyz", s.handleReadyz)

	admMux := http.NewServeMux()
	admMux.HandleFunc("/debug/info", s.handleDebugInfo)
	admMux.HandleFunc("/debug/state", s.handleDebugState)
	admMux.HandleFunc("/debug/command", s.handleDebugCommand)
	admMux.HandleFunc("/schema", s.handleSchema)
	admMux.HandleFunc("/metrics", s.handleMetrics)
	admMux.HandleFunc("/livez", s.handleLivez)
	admMux.HandleFunc("/readyz", s.handleReadyz)

	s.publicSrv = &http.Server{Handler: pubMux, ReadHeaderTimeout: 10 * time.Second}
	s.adminSrv = &http.Server{Handler: admMux, ReadHeaderTimeout: 10 * time.Second}

	return nil
}

// Serve runs the HTTP listeners and simulation tick loop until ctx is cancelled or a tick panics.
func (s *Server) Serve(ctx context.Context) error {
	pubDone := make(chan error, 1)
	admDone := make(chan error, 1)

	go func() { pubDone <- s.publicSrv.Serve(s.publicLn) }()
	go func() { admDone <- s.adminSrv.Serve(s.adminLn) }()

	s.ready.Store(true)

	halted, panicVal := s.runLoop(ctx)

	s.ready.Store(false)

	shutdownErr := s.shutdown(halted, pubDone, admDone)
	if halted {
		return fmt.Errorf("%w: %v", ErrHalted, panicVal)
	}

	return shutdownErr
}

// Close releases listeners and resources on a server that was booted but never served.
func (s *Server) Close() error {
	var errs []error

	if s.publicLn != nil {
		if err := s.publicLn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}

		s.publicLn = nil
	}

	if s.adminLn != nil {
		if err := s.adminLn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}

		s.adminLn = nil
	}

	if closer, ok := s.opts.Auth.(interface{ Close() }); ok {
		closer.Close()
	}

	if s.snapWriter != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.snapWriter.Close(ctx)

		cancel()

		s.snapWriter = nil
	}

	if s.w != nil {
		errs = append(errs, s.w.Close())
		s.w = nil
	}

	return errors.Join(errs...)
}

func (s *Server) runLoop(ctx context.Context) (bool, any) {
	ticker := time.NewTicker(s.w.Interval())
	defer ticker.Stop()

	var (
		snapTicker *time.Ticker
		snapCh     <-chan time.Time
	)

	if s.snapWriter != nil {
		snapTicker = time.NewTicker(s.opts.SnapshotInterval)
		defer snapTicker.Stop()

		snapCh = snapTicker.C
	}

	var inputs []world.InputItem

	for {
		select {
		case <-ctx.Done():
			return false, nil
		case req := <-s.debugStateReq:
			req <- s.captureDebugState()
		case <-snapCh:
			if err := s.submitSnapshot(); err != nil {
				return true, err
			}
		case <-ticker.C:
			halted, val := s.stepOne(&inputs)
			if halted {
				return true, val
			}
		}
	}
}

func (s *Server) stepOne(inputs *[]world.InputItem) (bool, any) {
	start := time.Now()
	in := (*inputs)[:0]
	in = append(in, s.sessions.Poll()...)
	in = s.sessions.Inputs(in)

	debugWaiters := s.drainDebugCommands(&in)

	if s.hostLink != nil {
		in = s.hostLink.Admit(in)
	}

	*inputs = in

	var (
		res      world.TickResult
		tickErr  error
		panicked bool
		panicVal any
	)

	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				panicVal = r
				s.opts.Log.Error().
					Interface("panic", r).
					Bytes("stack", debug.Stack()).
					Uint64("tick", uint64(s.w.TickNum())).
					Msg("mid-tick panic; halting shard")
			}
		}()

		res, tickErr = s.w.Tick(in...)
	}()

	if panicked {
		if s.snapWriter != nil {
			_ = snapshot.Quarantine(s.opts.SnapshotDir)
		}

		return true, panicVal
	}

	if tickErr != nil {
		return true, tickErr
	}

	s.ticksTotal.Add(1)
	s.lastTickNs.Store(time.Since(start).Nanoseconds())

	s.resolveDebugCommands(debugWaiters, res.Replies)

	if s.hostLink != nil {
		s.hostLink.Committed(&res)
	}

	frames := s.builder.BuildTick(res)
	s.sessions.Publish(frames)

	// Drain any waiting /debug/state queries between ticks.
	for {
		select {
		case req := <-s.debugStateReq:
			req <- s.captureDebugState()
		default:
			return false, nil
		}
	}
}

func (s *Server) drainDebugCommands(in *[]world.InputItem) []debugCmdCall {
	var waiters []debugCmdCall

	for {
		select {
		case call := <-s.debugCmdReq:
			*in = append(*in, call.item)
			waiters = append(waiters, call)
		default:
			return waiters
		}
	}
}

func (s *Server) resolveDebugCommands(waiters []debugCmdCall, replies []world.Reply) {
	if len(waiters) == 0 {
		return
	}

	for _, w := range waiters {
		var matched world.Reply

		for _, r := range replies {
			if r.Sender == w.item.Sender && r.Seq == w.item.Seq {
				matched = r
				break
			}
		}

		select {
		case w.reply <- matched:
		default:
		}
	}
}

func (s *Server) submitSnapshot() error {
	if s.snapWriter == nil {
		return nil
	}

	data, err := snapshot.Encode(s.w, s.opts.BuildStamp)
	if err != nil {
		return err
	}

	return s.snapWriter.Submit(s.w.TickNum(), data)
}

func (s *Server) closeSnapshots(ctx context.Context, halted bool) error {
	if s.snapWriter == nil {
		return nil
	}

	writer := s.snapWriter
	s.snapWriter = nil

	if halted {
		_ = writer.Close(ctx)
		return nil
	}

	var errs []error
	if err := s.submitSnapshotWith(writer); err != nil {
		errs = append(errs, fmt.Errorf("server: final snapshot encode: %w", err))
	}

	if err := writer.Close(ctx); err != nil {
		errs = append(errs, fmt.Errorf("server: final snapshot write: %w", err))
	}

	return errors.Join(errs...)
}

func (s *Server) submitSnapshotWith(writer *snapshot.Writer) error {
	data, err := snapshot.Encode(s.w, s.opts.BuildStamp)
	if err != nil {
		return err
	}

	return writer.Submit(s.w.TickNum(), data)
}

// Guaranteed clean shutdown order:
// 1. Stop session intake, send Goodbye(STOPPING) + drain sessions.
// 2. Final snapshot + Durable notification (skipped on halt).
// 3. HostLink.Close.
// 4. Close HTTP listeners & world.
func (s *Server) shutdown(halted bool, pubDone, admDone <-chan error) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultShutdownBudget)
	defer cancel()

	var errs []error

	if err := s.sessions.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("server: shutdown sessions: %w", err))
	}

	if err := s.closeSnapshots(ctx, halted); err != nil {
		errs = append(errs, err)
	}

	if s.hostLink != nil {
		if err := s.hostLink.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("server: close host link: %w", err))
		}
	}

	errs = append(errs, shutdownHTTP(s.publicSrv, pubDone))
	errs = append(errs, shutdownHTTP(s.adminSrv, admDone))

	s.publicLn = nil
	s.adminLn = nil

	if closer, ok := s.opts.Auth.(interface{ Close() }); ok {
		closer.Close()
	}

	if s.w != nil {
		errs = append(errs, s.w.Close())
		s.w = nil
	}

	return errors.Join(errs...)
}

func shutdownHTTP(srv *http.Server, done <-chan error) error {
	if srv == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	var err error

	if sErr := srv.Shutdown(ctx); sErr != nil {
		if errors.Is(sErr, context.DeadlineExceeded) {
			err = srv.Close()
		} else {
			err = errors.Join(sErr, srv.Close())
		}
	}

	if done != nil {
		if serveErr := <-done; serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			err = errors.Join(err, serveErr)
		}
	}

	return err
}

// -------------------------------------------------------------------------------------------------
// HTTP handlers (probes, /debug/*, /schema, /metrics)
// -------------------------------------------------------------------------------------------------

func (s *Server) handleLivez(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if !s.ready.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("not ready\n"))

		return
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ready\n"))
}

func (s *Server) handleSchema(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.schemaJSON)
}

func (s *Server) handleDebugInfo(w http.ResponseWriter, _ *http.Request) {
	info := map[string]any{
		"tick":           s.ticksTotal.Load(),
		"uptimeSec":      time.Since(s.startedAt).Seconds(),
		"schemaHash":     s.schema.SchemaHash,
		"schemaRevision": s.schema.SchemaRevision,
		"acceptedHashes": slices.Clone(s.AcceptedHashes()),
		"sessions":       s.sessions.ConnectedCount(),
		"buildStamp":     s.opts.BuildStamp,
		"tickRateHz":     s.w.TickRate(),
	}

	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleDebugState(w http.ResponseWriter, r *http.Request) {
	respCh := make(chan map[string]any, 1)

	select {
	case s.debugStateReq <- respCh:
	case <-r.Context().Done():
		http.Error(w, "request cancelled", http.StatusRequestTimeout)
		return
	case <-time.After(2 * time.Second):
		http.Error(w, "tick loop busy", http.StatusServiceUnavailable)
		return
	}

	select {
	case state := <-respCh:
		writeJSON(w, http.StatusOK, state)
	case <-r.Context().Done():
		http.Error(w, "request cancelled", http.StatusRequestTimeout)
	case <-time.After(2 * time.Second):
		http.Error(w, "state timeout", http.StatusServiceUnavailable)
	}
}

func (s *Server) handleDebugCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxDebugBodyBytes))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}

	var req struct {
		Name   string          `json:"name"`
		Sender string          `json:"sender"`
		Body   json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	tid, decoded, err := s.w.DecodeCommandJSON(req.Name, req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	sender := world.Identity(req.Sender)
	if sender == "" {
		sender = "debug"
	}

	seq := uint64(time.Now().UnixNano())
	replyCh := make(chan world.Reply, 1)

	call := debugCmdCall{
		item: world.InputItem{
			Sender: sender,
			Seq:    seq,
			TypeID: tid,
			Body:   decoded,
		},
		reply: replyCh,
	}

	select {
	case s.debugCmdReq <- call:
	case <-r.Context().Done():
		http.Error(w, "cancelled", http.StatusRequestTimeout)
		return
	case <-time.After(2 * time.Second):
		http.Error(w, "queue full", http.StatusServiceUnavailable)
		return
	}

	select {
	case rep := <-replyCh:
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      rep.OK(),
			"code":    rep.Code,
			"message": rep.Message,
		})
	case <-r.Context().Done():
		http.Error(w, "cancelled", http.StatusRequestTimeout)
	case <-time.After(5 * time.Second):
		http.Error(w, "reply timeout", http.StatusGatewayTimeout)
	}
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)

	_, _ = fmt.Fprintf(w,
		"# TYPE world_ticks_total counter\nworld_ticks_total %d\n"+
			"# TYPE world_sessions_connected gauge\nworld_sessions_connected %d\n"+
			"# TYPE world_last_tick_duration_seconds gauge\nworld_last_tick_duration_seconds %.9f\n",
		s.ticksTotal.Load(),
		s.sessions.ConnectedCount(),
		float64(s.lastTickNs.Load())/float64(time.Second),
	)
}

func (s *Server) captureDebugState() map[string]any {
	maps := make(map[string][]world.DebugEntry)
	for _, m := range s.w.SyncMaps() {
		maps[m.Name()] = m.DebugEntries()
	}

	vars := make(map[string]any)
	for _, v := range s.w.SyncVars() {
		vars[v.Name()] = v.DebugValue()
	}

	players := make(map[string][]world.DebugEntry)
	for _, p := range s.w.SyncPlayers() {
		players[p.Name()] = p.DebugEntries()
	}

	return map[string]any{
		"tick":        s.w.TickNum(),
		"syncMaps":    maps,
		"syncVars":    vars,
		"syncPlayers": players,
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "marshal failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
	_, _ = w.Write([]byte("\n"))
}
