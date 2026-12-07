// Command livehost serves the ShatterMark shard of the golden corpus on a real host, for the live
// tests of clients in other languages: the same types as clients/golden/corpus, behind the same
// session service a game's shard has.
//
// It listens on 127.0.0.1 at a port the system picks, and says which on standard output. A test
// drives it with lines on standard input, each answered by one line on standard output:
//
//	(at start)                       ready port=<port> stream_epoch=<n> targets=<n>
//	restart                          stops the host and boots it again on the same journal, as a
//	                                 shard that restarted: ready port=<port> stream_epoch=<n> ...
//	mirror <identity>                opens a session as the identity, which ends any other
//	                                 session it has, applies it to a Go replica.Mirror up to the
//	                                 end of the baseline and closes it: mirror tick=<n> state=<json>
//	attack <identity> <entity> <n>   sends one Attack as the identity and waits for its reply, in
//	                                 a frame or in a reply batch: attacked code=<reply code>
//	                                 tick=<n>, the frame's tick or the one the batch names
//	stats                            stats opened=<n> superseded=<n> admitted=<n> duplicate=<n>
//	                                 replayed=<n> restarted=<n> orphaned=<n> stale=<n> closed=<n>
//	                                 flooded=<n> lagged=<n> stalled=<n> said=<n> answered=<n>
//	                                 gone=<n> unanswered=<n> cut=<n> unwritten=<n> waiting=<n>
//	                                 (the last seven are the goodbyes: transport.GoodbyeStats)
//	stop                             stops the host cleanly: stopped
//
// A line it cannot serve is answered "error <text>". The end of standard input stops it like
// "stop", so that it does not outlive the test that started it. The state is the canonical JSON
// of package golden. Identities are the X-Player-Id of DEV authentication.
package main

import (
	"bufio"
	"context"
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

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shatter/combat"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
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

// Seed spawns the entities a client can hit: the run's starting state.
type Seed struct {
	Targets  int
	Entities cardinal.Entities
	Health   cardinal.Write[combat.Health]
}

// Run implements the system.
func (s Seed) Run(cardinal.Tick) {
	for range s.Targets {
		s.Health.Set(s.Entities.Spawn("world"), combat.Health{Current: 100, Max: 100})
	}
}

// live is the host being served, and what it takes to boot the next one.
type live struct {
	opts    host.Options
	mods    []cardinal.ModuleDef
	lock    *wire.Lock
	targets int

	host   *host.Host
	cancel context.CancelFunc
	done   chan error
}

func run(args []string, in io.Reader, out, errOut io.Writer) int {
	flags := flag.NewFlagSet("livehost", flag.ContinueOnError)
	flags.SetOutput(errOut)

	journalDir := flags.String("journal", "", "journal directory (required)")
	tickRate := flags.Int("tick-rate", defaultTickRate, "ticks per second")
	targets := flags.Int("targets", defaultTargets, "entities with Health")
	maxPending := flags.Int("max-pending", 0,
		"commands of one session that may wait for a tick before the session is ended as flooding (0: the default)")

	if err := flags.Parse(args); err != nil {
		return host.ExitUsage
	}

	if *journalDir == "" {
		fmt.Fprintln(errOut, "livehost: -journal is required")

		return host.ExitUsage
	}

	lock, err := wire.ParseLock(combat.WireLock())
	if err != nil {
		fmt.Fprintln(errOut, "livehost:", err)

		return host.ExitUsage
	}

	l := &live{
		opts: host.Options{
			Project:       "golden",
			ShardID:       "livehost",
			TickRate:      *tickRate,
			Listen:        "127.0.0.1:0",
			JournalDir:    *journalDir,
			Lock:          combat.WireLock(),
			Codecs:        combat.WireCodecs(),
			Authenticator: transport.DevAuthenticator{},
			Sessions:      transport.Options{MaxPending: *maxPending},
			Log:           zerolog.New(errOut).Level(zerolog.WarnLevel),
		},
		mods: []cardinal.ModuleDef{
			combat.Module(),
			cardinal.Module("arena", cardinal.Init(Seed{Targets: *targets})),
		},
		lock:    lock,
		targets: *targets,
	}

	if err = l.start(out); err != nil {
		fmt.Fprintln(errOut, "livehost:", err)

		return host.ExitUsage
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

	if err = l.stop(); err != nil {
		fmt.Fprintln(errOut, "livehost:", err)

		return host.ExitFailed
	}

	fmt.Fprintln(out, "stopped")

	return host.ExitOK
}

// start boots a host on the journal and serves it.
func (l *live) start(out io.Writer) error {
	h, err := host.New(l.opts, l.mods...)
	if err != nil {
		return fmt.Errorf("boot the host: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	l.host, l.cancel, l.done = h, cancel, make(chan error, 1)

	go func() { l.done <- h.Serve(ctx) }()

	_, port, err := net.SplitHostPort(h.Addr().String())
	if err != nil {
		return fmt.Errorf("read the host's address: %w", err)
	}

	fmt.Fprintf(out, "ready port=%s stream_epoch=%d targets=%d\n", port, h.StreamEpoch(), l.targets)

	return nil
}

// stop shuts the host down cleanly.
func (l *live) stop() error {
	l.cancel()

	if err := <-l.done; err != nil {
		return fmt.Errorf("serve the host: %w", err)
	}

	return nil
}

// serve answers one line of the test.
func (l *live) serve(out io.Writer, fields []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()

	switch {
	case fields[0] == "restart" && len(fields) == 1:
		if err := l.stop(); err != nil {
			return err
		}

		return l.start(out)
	case fields[0] == "mirror" && len(fields) == 2: //nolint:mnd // the verb and its argument
		return l.mirror(ctx, out, fields[1])
	case fields[0] == "attack" && len(fields) == 4: //nolint:mnd // the verb and its arguments
		return l.attack(ctx, out, fields[1], fields[2], fields[3])
	case fields[0] == "stats" && len(fields) == 1:
		s := l.host.SessionStats()
		fmt.Fprintf(out, "stats opened=%d superseded=%d admitted=%d duplicate=%d",
			s.Opened, s.Superseded, s.Admitted, s.Duplicate)
		fmt.Fprintf(out, " replayed=%d restarted=%d orphaned=%d stale=%d", s.Replayed, s.Restarted, s.Orphaned, s.Stale)
		fmt.Fprintf(out, " closed=%d flooded=%d lagged=%d stalled=%d", s.Closed, s.Flooded, s.Lagged, s.Stalled)

		g := l.host.Goodbyes()
		fmt.Fprintf(out, " said=%d answered=%d gone=%d unanswered=%d cut=%d unwritten=%d waiting=%d\n",
			g.Said, g.Answered, g.Gone, g.Unanswered, g.Cut, g.Unwritten, g.Waiting)

		return nil
	}

	return fmt.Errorf("unknown command %q", strings.Join(fields, " "))
}

// session is a session of the program's own, applied to a mirror.
type session struct {
	stream *transport.ClientSession
	mirror *replica.Mirror
	close  func()
}

// open opens a session as the identity and applies it up to the end of its baseline.
func (l *live) open(ctx context.Context, identity string) (*session, error) {
	httpClient, closeIdle := transport.NewH2CClient()
	ctx, cancel := context.WithCancel(ctx)
	mirror := replica.NewMirror(l.host.Catalog())

	stream, err := transport.NewClient(httpClient, "http://"+l.host.Addr().String()).
		Open(ctx, mirror.Hello(), http.Header{transport.DevPlayerIDHeader: {identity}})
	if err != nil {
		cancel()
		closeIdle()

		return nil, fmt.Errorf("open a session: %w", err)
	}

	s := &session{stream: stream, mirror: mirror, close: func() {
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
func (s *session) next() error {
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
		uint64(s.mirror.Tick()), golden.MirrorState(l.host.Catalog(), l.lock, s.mirror))

	return nil
}

func (l *live) attack(ctx context.Context, out io.Writer, identity, target, amount string) error {
	entity, err := strconv.ParseUint(target, 10, 64)
	if err != nil {
		return fmt.Errorf("the entity: %w", err)
	}

	points, err := strconv.ParseInt(amount, 10, 32)
	if err != nil {
		return fmt.Errorf("the amount: %w", err)
	}

	command := combat.Attack{Target: cardinal.Entity(entity), Amount: int32(points)}

	id, payload, err := golden.Encode(l.host.Catalog(), command)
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

	// The replies are read after every message, and not only when the mirror's tick has moved: the
	// reply to a command the game declared durable comes in a batch of its own, outside the frames.
	for {
		if err = s.next(); err != nil {
			return err
		}

		for _, reply := range s.mirror.Replies() {
			if reply.Seq != 1 {
				continue
			}

			// A reply of a frame is of the frame's tick. One of a batch names its tick itself: the
			// mirror may hold a later tick by the time the shard's journal has the one that answered.
			tick := s.mirror.Tick()
			if reply.Tick != 0 {
				tick = reply.Tick
			}

			fmt.Fprintf(out, "attacked code=%d tick=%d\n", int32(reply.Code), uint64(tick))

			return nil
		}
	}
}
