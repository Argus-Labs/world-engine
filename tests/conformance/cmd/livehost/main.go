// Command livehost serves the ShatterMark shard of the golden corpus on a real host, for the live
// tests of clients in other languages: the same types as tests/conformance/corpus, behind the same
// session service a game's shard has.
//
// It listens on 127.0.0.1 at a port the system picks, and says which on standard output. A test
// drives it with lines on standard input, each answered by one line on standard output:
//
//	(at start)                       ready port=<port> stream_epoch=<n> targets=<n>
//	restart                          stops the host and boots it again on the same snapshot dir, as a
//	                                 shard that restarted: ready port=<port> stream_epoch=<n> ...
//	mirror <identity>                opens a session as the identity, which ends any other
//	                                 session it has, applies it to a Go sync.Mirror up to the
//	                                 end of the baseline and closes it: mirror tick=<n> state=<json>
//	attack <identity> <entity> <n>   sends one Attack as the identity and waits for its reply, in
//	                                 the tick frame: attacked code=<reply code> tick=<n>
//	stats                            stats opened=<n> superseded=<n> admitted=<n> duplicate=<n>
//	                                 replayed=<n> restarted=<n> orphaned=<n> stale=<n> closed=<n>
//	                                 flooded=<n> lagged=<n> said=<n> answered=<n>
//	                                 gone=<n> unanswered=<n> cut=<n> unwritten=<n> waiting=<n>
//	                                 (the last seven are the goodbyes: session.GoodbyeStats)
//	stop                             stops the host cleanly: stopped
//
// A line it cannot serve is answered "error <text>". The end of standard input stops it like
// "stop", so that it does not outlive the test that started it. The state is the canonical JSON
// of package conformance. Identities are the X-Player-Id of DEV authentication.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/argus-labs/world-engine/tests/conformance"
	"github.com/argus-labs/world-engine/tests/conformance/shatter/combat"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// callTimeout bounds one session the program opens for itself.
const callTimeout = 20 * time.Second

// What the shard is when no flag says otherwise.
const (
	defaultTickRate = 50
	defaultTargets  = 3
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// seededGame wraps combat.Game and seeds the initial Health targets on Init.
type seededGame struct {
	*combat.Game

	targets int
}

// Init spawns the entities a client can hit: the run's starting state.
func (g *seededGame) Init(ctx *world.Context) {
	for range g.targets {
		g.Health.Set(ctx.Entities.Spawn("world"), combat.Health{Current: 100, Max: 100})
	}
}

// live is the host being served, and what it takes to boot the next one.
type live struct {
	opts    server.Options
	factory world.Factory
	lock    *wire.Lock
	targets int

	host   *server.Server
	cancel context.CancelFunc
	done   chan error
}

func run(args []string, in io.Reader, out, errOut io.Writer) int {
	flags := flag.NewFlagSet("livehost", flag.ContinueOnError)
	flags.SetOutput(errOut)

	lifetime := flags.Duration("token-lifetime", time.Hour, "lifetime of a test game token")
	argus := flags.Bool("test-argus", false, "start the local test sign-in service")
	snapshotDir := flags.String("snapshots", "", "snapshot directory (required)")
	tickRate := flags.Int("tick-rate", defaultTickRate, "ticks per second")
	targets := flags.Int("targets", defaultTargets, "entities with Health")
	maxPending := flags.Int("max-pending", 0,
		"commands of one session that may wait for a tick before the session is ended as flooding (0: the default)")

	if err := flags.Parse(args); err != nil {
		return server.ExitUsage
	}

	if *snapshotDir == "" {
		fmt.Fprintln(errOut, "livehost: -snapshots is required")

		return server.ExitUsage
	}

	lock, err := wire.ParseLock(combat.WireLock())
	if err != nil {
		fmt.Fprintln(errOut, "livehost:", err)

		return server.ExitUsage
	}

	targetCount := *targets

	l := &live{
		opts: server.Options{
			Project:       "golden",
			ShardID:       "livehost",
			TickRate:      *tickRate,
			Listen:        "127.0.0.1:0",
			SnapshotDir:   *snapshotDir,
			Lock:          combat.WireLock(),
			Codecs:        combat.WireCodecs(),
			Authenticator: session.DevAuthenticator{},
			Sessions:      session.Options{MaxPending: *maxPending},
			Log:           zerolog.New(errOut).Level(zerolog.WarnLevel),
		},
		factory: func(reg *world.Registry) world.Game {
			return &seededGame{Game: combat.New(reg), targets: targetCount}
		},
		lock:    lock,
		targets: targetCount,
	}

	if *argus {
		provider, loginErr := l.testLogin(*lifetime)
		if loginErr != nil {
			fmt.Fprintln(errOut, "livehost:", loginErr)
			return server.ExitFailed
		}
		defer provider.Close()
	}

	if err = l.start(out); err != nil {
		fmt.Fprintln(errOut, "livehost:", err)

		return server.ExitUsage
	}

	lines := bufio.NewScanner(in)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) == 0 {
			continue
		}

		if fields[0] == "stop" {
			break
		}

		if err = l.serve(out, fields); err != nil {
			fmt.Fprintln(out, "error", strings.ReplaceAll(err.Error(), "\n", " "))
		}
	}

	scanErr := lines.Err()
	stopErr := l.stop()

	if scanErr != nil {
		fmt.Fprintln(errOut, "livehost: read input:", scanErr)
	}

	if stopErr != nil {
		fmt.Fprintln(errOut, "livehost:", stopErr)
	}

	if scanErr != nil || stopErr != nil {
		return server.ExitFailed
	}

	fmt.Fprintln(out, "stopped")

	return server.ExitOK
}

// start boots a host on the snapshot directory and waits until the first tick (including Init) has
// run so callers connecting immediately observe the seeded world.
func (l *live) start(out io.Writer) error {
	h, err := server.New(l.opts, l.factory)
	if err != nil {
		return fmt.Errorf("boot the host: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	l.host, l.cancel, l.done = h, cancel, done

	go func() { done <- h.Serve(ctx) }()

	readyCtx, readyCancel := context.WithTimeout(context.Background(), callTimeout)
	defer readyCancel()

	if err = l.waitReady(readyCtx, h.Addr().String(), done); err != nil {
		return err
	}

	_, port, err := net.SplitHostPort(h.Addr().String())
	if err != nil {
		return errors.Join(fmt.Errorf("read the host's address: %w", err), l.stop())
	}

	fmt.Fprintf(
		out,
		"ready port=%s stream_epoch=%d targets=%d auth=%s\n",
		port,
		h.StreamEpoch(),
		l.targets,
		l.opts.ArgusAuthURL,
	)

	return nil
}

func (l *live) waitReady(ctx context.Context, addr string, done <-chan error) error {
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()

	client := &http.Client{Timeout: time.Second, Transport: transport}
	url := "http://" + addr + "/readyz"

	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return errors.Join(fmt.Errorf("build readyz request: %w", err), l.stop())
		}

		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}

		select {
		case serveErr := <-done:
			cancel := l.cancel
			l.host, l.cancel, l.done = nil, nil, nil

			if cancel != nil {
				cancel()
			}

			return fmt.Errorf("host stopped before becoming ready: %w", serveErr)
		case <-ctx.Done():
			return errors.Join(fmt.Errorf("wait for host readiness: %w", ctx.Err()), l.stop())
		case <-ticker.C:
		}
	}
}

// stop shuts the host down cleanly. Calling stop on a host that is not running is a no-op.
func (l *live) stop() error {
	if l.done == nil {
		return nil
	}

	cancel, done := l.cancel, l.done
	l.host, l.cancel, l.done = nil, nil, nil

	cancel()

	if err := <-done; err != nil {
		return fmt.Errorf("serve the host: %w", err)
	}

	return nil
}

// serve answers one line of the test.
func (l *live) serve(out io.Writer, fields []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()

	switch fields[0] {
	case "restart":
		if len(fields) != 1 {
			break
		}

		if err := l.stop(); err != nil {
			return err
		}

		return l.start(out)
	case "mirror":
		if len(fields) != 2 {
			break
		}

		return l.mirror(ctx, out, fields[1])
	case "attack":
		if len(fields) != 4 {
			break
		}

		return l.attack(ctx, out, fields[1], fields[2], fields[3])
	case "stats":
		if len(fields) != 1 {
			break
		}

		if l.host == nil {
			return errors.New("host is not running")
		}

		s := l.host.SessionStats()
		fmt.Fprintf(out, "stats opened=%d superseded=%d admitted=%d duplicate=%d",
			s.Opened, s.Superseded, s.Admitted, s.Duplicate)
		fmt.Fprintf(out, " replayed=%d restarted=%d orphaned=%d stale=%d",
			s.Replayed, s.Restarted, s.Orphaned, s.Stale)
		fmt.Fprintf(out, " closed=%d flooded=%d lagged=%d", s.Closed, s.Flooded, s.Lagged)

		g := l.host.Goodbyes()
		fmt.Fprintf(out, " said=%d answered=%d gone=%d unanswered=%d cut=%d unwritten=%d waiting=%d\n",
			g.Said, g.Answered, g.Gone, g.Unanswered, g.Cut, g.Unwritten, g.Waiting)

		return nil
	}

	return fmt.Errorf("unknown command %q", strings.Join(fields, " "))
}

// probeSession is a session of the program's own, applied to a mirror.
type probeSession struct {
	stream *session.ClientSession
	mirror *sync.Mirror
	close  func()
}

// open opens a session as the identity and applies it up to the end of its baseline.
func (l *live) open(ctx context.Context, identity string) (*probeSession, error) {
	if l.host == nil {
		return nil, errors.New("host is not running")
	}

	httpClient, closeIdle := session.NewH2CClient()
	ctx, cancel := context.WithCancel(ctx)
	mirror := sync.NewMirror(l.host.Catalog())

	stream, err := session.NewClient(httpClient, "http://"+l.host.Addr().String()).
		Open(ctx, mirror.Hello(), session.DevPlayer(identity))
	if err != nil {
		cancel()
		closeIdle()

		return nil, fmt.Errorf("open a session: %w", err)
	}

	s := &probeSession{stream: stream, mirror: mirror, close: func() {
		_ = stream.Close()

		cancel()
		closeIdle()
	}}

	for !mirror.Ready() {
		if err = s.next(); err != nil {
			s.close()

			return nil, err
		}
	}

	return s, nil
}

// next applies the session's next message.
func (s *probeSession) next() error {
	message, err := s.stream.Receive()
	if err != nil {
		return fmt.Errorf("receive on the session: %w", err)
	}

	if err = s.mirror.Apply(message); err != nil {
		return fmt.Errorf("apply a server message: %w", err)
	}

	return nil
}

func (l *live) mirror(ctx context.Context, out io.Writer, identity string) error {
	s, err := l.open(ctx, identity)
	if err != nil {
		return err
	}
	defer s.close()

	fmt.Fprintf(out, "mirror tick=%d state=%s\n",
		uint64(s.mirror.Tick()), conformance.MirrorState(l.host.Catalog(), l.lock, s.mirror))

	return nil
}

func (l *live) attack(ctx context.Context, out io.Writer, identity, target, amount string) error {
	if l.host == nil {
		return errors.New("host is not running")
	}

	entity, err := strconv.ParseUint(target, 10, 64)
	if err != nil {
		return fmt.Errorf("the entity: %w", err)
	}

	points, err := strconv.ParseInt(amount, 10, 32)
	if err != nil {
		return fmt.Errorf("the amount: %w", err)
	}

	command := combat.Attack{Target: world.Entity(entity), Amount: int32(points)}

	id, payload, err := conformance.Encode(l.host.Catalog(), command)
	if err != nil {
		return fmt.Errorf("encode the command: %w", err)
	}

	s, err := l.open(ctx, identity)
	if err != nil {
		return err
	}
	defer s.close()

	// The session is of a client that has just started: its numbers begin at 1.
	if err = s.stream.Send(1, id, payload); err != nil {
		return fmt.Errorf("send the command: %w", err)
	}

	for {
		if err = s.next(); err != nil {
			return err
		}

		for _, reply := range s.mirror.Replies() {
			if reply.Seq != 1 {
				continue
			}

			tick := s.mirror.Tick()

			fmt.Fprintf(out, "attacked code=%d tick=%d\n", int32(reply.Code), uint64(tick))

			return nil
		}
	}
}
