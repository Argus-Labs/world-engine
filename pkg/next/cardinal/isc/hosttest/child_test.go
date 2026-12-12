package hosttest_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// -------------------------------------------------------------------------------------------------
// The children: this test binary, run as a shard, as the broker, or as a replay
// -------------------------------------------------------------------------------------------------

const (
	// envChild, when set, makes the test binary a child of the given kind: it runs none of its tests.
	envChild = "ISC_HOSTTEST_CHILD"
	// envSide is the shard a child is, envLife the life of its journal, and envNATS the broker's URL.
	envSide = "ISC_HOSTTEST_SIDE"
	envLife = "ISC_HOSTTEST_LIFE"
	envNATS = "ISC_HOSTTEST_NATS"
	// envDuplicates is the duplicate window the shard's link asks for, a duration.
	envDuplicates = "ISC_HOSTTEST_DUPLICATES"
	// envKill arms a kill point from the start of the process: "<point>:<nth>".
	envKill = "ISC_HOSTTEST_KILL"
	// envBrokerPort and envBrokerDir are the port and the store directory of a broker child.
	envBrokerPort = "ISC_HOSTTEST_BROKER_PORT"
	envBrokerDir  = "ISC_HOSTTEST_BROKER_DIR"

	childShard  = "shard"
	childBroker = "broker"

	// reportFD is the file descriptor a child writes its reports on.
	reportFD = 3

	// exitOrphaned is a child's exit status when its parent has gone, and exitSetup when it could
	// not start.
	exitOrphaned = 3
	exitSetup    = 4

	// childLifetime bounds the life of a child, whatever becomes of its parent.
	childLifetime = 20 * time.Minute
)

// TestMain runs the tests, or, in a process one of them started, the shard or the broker.
func TestMain(m *testing.M) {
	switch kind := os.Getenv(envChild); kind {
	case "":
		os.Exit(m.Run())
	case childShard:
		shardMain()
	case childBroker:
		brokerMain()
	default:
		fmt.Fprintf(os.Stderr, "unknown child kind %q\n", kind)
		os.Exit(exitSetup)
	}
}

// refuse ends a child that could not start.
func refuse(what string, err error) {
	fmt.Fprintf(os.Stderr, "%s: %v\n", what, err)
	os.Exit(exitSetup)
}

// emitter writes reports on the report descriptor, one line each.
type emitter struct {
	mu  sync.Mutex
	out *os.File
}

func (e *emitter) emit(r report) {
	line, err := json.Marshal(r)
	if err != nil {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	_, _ = e.out.Write(append(line, '\n'))
}

// shardMain is the main function of the game, as a game writes it: its lock, what it decides in
// code, the link among it, and host.Main, which reads the rest from the environment and its mode
// from the command line. It does not return.
func shardMain() {
	g := game{west: os.Getenv(envSide) == westName, life: 1}

	if text := os.Getenv(envLife); text != "" {
		life, err := strconv.ParseUint(text, 10, 32)
		if err != nil {
			refuse(envLife, err)
		}

		g.life = uint32(life)
	}

	mods := g.modules()

	lock, catalog, err := wireOf(mods)
	if err != nil {
		refuse("the game's wire lock", err)
	}

	host.Wire(lock)

	// A replay serves nothing: it has no link, and nobody to report to.
	serving := len(os.Args) == 1

	host.Configure(func(opts *host.Options) {
		// Whatever the environment says, a test's servers take ports the system picks: the link
		// offers its operations, so the shard has a management listener too.
		opts.Listen = "127.0.0.1:0"
		opts.ManagementListen = "127.0.0.1:0"

		// In every mode: the limits are part of the config hash a replay checks the journal with.
		limitOutbox(opts, g.address())

		// The link is built here, where the host's meter provider is known.
		var f *fixture

		if serving {
			f = childFixture(g, catalog, linkMeter(opts))
			opts.Links = f.links()
			opts.WrapStorage = f.wrapStorage
		}

		go control(os.Stdin, f)
	})

	time.AfterFunc(childLifetime, func() { os.Exit(exitOrphaned) })

	host.Main(mods...)
}

// connect connects to the broker at url, as a shard's process does: for as long as it takes, and
// again whenever the connection is lost. It does not wait for the broker to be there.
func connect(url, name string) (*nats.Conn, error) {
	conn, err := nats.Connect(url, nats.Name(name),
		nats.MaxReconnects(-1), nats.ReconnectWait(50*time.Millisecond), nats.RetryOnFailedConnect(true))
	if err != nil {
		return nil, fmt.Errorf("connect to the broker at %s: %w", url, err)
	}

	return conn, nil
}

// childFixture builds the fixture of a shard's process from its environment, with the meter its
// link registers its metrics with.
func childFixture(g game, catalog *wire.Catalog, meter metric.Meter) *fixture {
	conn, err := connect(os.Getenv(envNATS), string(g.address()))
	if err != nil {
		refuse("the broker", err)
	}

	opts := fixtureOptions{
		game: g, catalog: catalog, conn: conn, meter: meter,
		log:  zerolog.New(os.Stderr).With().Timestamp().Logger().Level(zerolog.InfoLevel),
		emit: (&emitter{out: os.NewFile(reportFD, "reports")}).emit,
	}

	opts.tickRate, _ = strconv.Atoi(os.Getenv("CARDINAL_TICK_RATE"))

	if text := os.Getenv(envDuplicates); text != "" {
		if opts.duplicates, err = time.ParseDuration(text); err != nil {
			refuse(envDuplicates, err)
		}
	}

	f, err := newFixture(opts)
	if err != nil {
		refuse("the fixture", err)
	}

	if point, nth, ok := strings.Cut(os.Getenv(envKill), ":"); ok {
		count, _ := strconv.Atoi(nth)
		f.arm(point, count)
	}

	return f
}

// control reads the parent's orders, one a line, until the parent goes away:
//
//	rate <min> <max>     post between min and max messages a tick
//	kill <point> <nth>   die the nth time the kill point is reached
//
// The parent holds the other end of the pipe for as long as it lives. A child whose parent has
// gone, a test run that timed out say, has nobody to serve, and exits.
func control(in io.Reader, f *fixture) {
	scanner := bufio.NewScanner(in)

	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if f == nil || len(fields) != 3 {
			continue
		}

		switch fields[0] {
		case "rate":
			low, _ := strconv.ParseUint(fields[1], 10, 32)
			high, _ := strconv.ParseUint(fields[2], 10, 32)

			f.setRate(Rate{Min: uint32(low), Max: uint32(high)})
		case "kill":
			nth, _ := strconv.Atoi(fields[2])

			f.arm(fields[1], nth)
		}
	}

	os.Exit(exitOrphaned)
}

// brokerMain runs the broker: an embedded nats-server with JetStream, on a port the system picks
// unless the parent names the one an earlier process had, storing under the directory the parent
// names. It stops cleanly when the parent closes its standard input, and does not return.
func brokerMain() {
	port, err := strconv.Atoi(os.Getenv(envBrokerPort))
	if err != nil {
		refuse(envBrokerPort, err)
	}

	srv, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: port, NoLog: true, NoSigs: true, MaxControlLine: 4096,
		DisableShortFirstPing: true, JetStream: true, StoreDir: os.Getenv(envBrokerDir),
	})
	if err != nil {
		refuse("build the broker", err)
	}

	go srv.Start()

	// A port that is taken shows as a server that never becomes ready.
	if !srv.ReadyForConnections(20 * time.Second) {
		refuse("start the broker", os.ErrDeadlineExceeded)
	}

	addr, ok := srv.Addr().(*net.TCPAddr)
	if !ok {
		refuse("the broker's address", os.ErrInvalid)
	}

	(&emitter{out: os.NewFile(reportFD, "reports")}).emit(report{Ev: evBroker, Port: addr.Port})

	time.AfterFunc(childLifetime, func() { os.Exit(exitOrphaned) })

	_, _ = io.Copy(io.Discard, os.Stdin)

	srv.Shutdown()
	srv.WaitForShutdown()
	os.Exit(0)
}
