package fullstack_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/examples/rampage/shard/game"
)

// -------------------------------------------------------------------------------------------------
// A shard that dies where it is told to
// -------------------------------------------------------------------------------------------------

// The serving process of TestKillAndRestart is this test binary, started with shardEnv set: the
// shard of the example as its main package builds it, with the journal's storage wrapped and the
// host's log hooked so that the process can end itself, with SIGKILL, at one point of its work.
// A kill from outside lands where the scheduler puts it, which is almost never in the few
// instructions between two steps of the journal; a kill from inside lands there every time.
const (
	// shardEnv makes the test binary serve the shard.
	shardEnv = "FULLSTACK_SHARD"
	// killAtEnv names the point the process dies at, killNthEnv which pass of the point after it
	// was armed, and killLingerEnv how long, in microseconds, it stays at the point first.
	killAtEnv     = "FULLSTACK_KILL_AT"
	killNthEnv    = "FULLSTACK_KILL_NTH"
	killLingerEnv = "FULLSTACK_KILL_LINGER_US"
)

// The points a process can be told to die at.
const (
	// killWritten: a batch of log records is with the file system and its sync has not returned.
	// The process stays there for a while, as one whose disk is slow to sync does, with its tick
	// loop running on, and then dies: the ticks it ran meanwhile are in no file.
	killWritten = "written"
	// killSynced: the sync has returned, and the journal has told nobody yet. No reply to a
	// durable command of the ticks it covers has left the shard, which holds them until then.
	killSynced = "synced"
	// killSnapshot: a snapshot is being written. The process dies a moment into the write, or
	// just after it.
	killSnapshot = "snapshot"
	// killAbort: a tick has aborted, and the log does not say so yet. If the tick's record is in
	// the file, the process that comes next runs it again and meets the abort itself.
	killAbort = "abort"
	// killAnywhere is no point of the process: the test kills it from outside.
	killAnywhere = "anywhere"
)

// abortMessage is the line the host logs when a tick aborts, before the journal marks the abort.
const abortMessage = "a tick aborted: a system panicked"

// killer ends the process at one point of its work, once it is armed.
type killer struct {
	point  string
	nth    int64
	linger time.Duration

	armed atomic.Bool
	hits  atomic.Int64
}

// due reports whether this pass of a point is the one to die at.
func (k *killer) due(point string) bool {
	return point == k.point && k.armed.Load() && k.hits.Add(1) == k.nth
}

// at is called by the goroutine that reached a point. It does not return from the pass the
// process dies at: the goroutine goes no further.
func (k *killer) at(point string) {
	if k.due(point) {
		time.Sleep(k.linger)
		die()
	}
}

// during is called by a goroutine that is about to do the work of a point. On the pass the
// process dies at, the work starts and the process dies while it is under way, or just after.
func (k *killer) during(point string) {
	if k.due(point) {
		time.AfterFunc(k.linger, die)
	}
}

// Run is the killer as a hook of the host's log.
func (k *killer) Run(_ *zerolog.Event, _ zerolog.Level, message string) {
	if message == abortMessage {
		k.at(killAbort)
	}
}

// die kills the process as the kernel's out-of-memory killer or a pulled plug would: nothing more
// is written, flushed or said.
func die() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)

	select {}
}

// killStorage is the journal's storage with the killer's points in it.
type killStorage struct {
	journal.Storage

	k *killer
}

func (s *killStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	err := s.Storage.AppendSegment(ctx, id, data)

	s.k.at(killWritten)

	return err //nolint:wrapcheck // the storage's own error
}

func (s *killStorage) SyncSegment(ctx context.Context, id uint64) error {
	err := s.Storage.SyncSegment(ctx, id)

	s.k.at(killSynced)

	return err //nolint:wrapcheck // the storage's own error
}

func (s *killStorage) WriteSnapshot(ctx context.Context, tick uint64, data []byte) error {
	s.k.during(killSnapshot)

	return s.Storage.WriteSnapshot(ctx, tick, data) //nolint:wrapcheck // the storage's own error
}

// shardMain is the main function of the shard, as the example's main package has it, with a
// killer when the environment asks for one. It does not return.
//
// It serves as host.Run does, with one difference: the log is one this function makes, so that
// the killer can be hooked into it. Run takes its log from the process's telemetry. Any other
// mode, such as a replay, is host.Main's.
func shardMain() {
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(host.ExitUsage)
	}

	cfg, err := game.ConfigFromEnv()
	if err != nil {
		fail(err)
	}

	mods, err := game.Modules(cfg)
	if err != nil {
		fail(err)
	}

	host.Wire(game.WireLock(), game.WireCodecs()...)
	host.Configure(game.Configure(cfg))

	if len(os.Args) > 1 {
		host.Main(mods...)
	}

	log := zerolog.New(os.Stdout).With().Timestamp().Logger()

	if point := os.Getenv(killAtEnv); point != "" {
		nth, err := strconv.ParseInt(os.Getenv(killNthEnv), 10, 64)
		if err != nil {
			fail(err)
		}

		linger, err := strconv.ParseInt(os.Getenv(killLingerEnv), 10, 64)
		if err != nil {
			fail(err)
		}

		k := &killer{point: point, nth: nth, linger: time.Duration(linger) * time.Microsecond}

		// The test arms the process once the sessions have played under it for a while.
		arm := make(chan os.Signal, 1)
		signal.Notify(arm, syscall.SIGUSR1)

		go func() {
			<-arm
			k.armed.Store(true)
		}()

		host.Configure(func(opts *host.Options) {
			opts.WrapStorage = func(inner journal.Storage) journal.Storage {
				return &killStorage{Storage: inner, k: k}
			}
		})

		log = log.Hook(k)
	}

	opts := host.FromEnv()
	opts.Log = log

	h, err := host.New(opts, mods...)
	if err != nil {
		fail(err)
	}

	// The process ends in this function, so the context is never given back.
	ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	if err := h.Serve(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(host.ExitFailed)
	}

	os.Exit(host.ExitOK)
}

// -------------------------------------------------------------------------------------------------
// The test's side
// -------------------------------------------------------------------------------------------------

// window is one kill as the test plans it: where the process dies, and how long the test waits
// for it to get there before it kills the process from outside.
type window struct {
	point    string
	nth      int
	linger   time.Duration
	patience time.Duration
}

// armed is the build TestKillAndRestart serves: this test binary, as shardMain has it.
func armed() build { return build{name: "armed", race: raceEnabled, self: true} }

// serveArmed starts this test binary as the shard on a journal directory, armed for a window or,
// when the window names no point, for none, and waits until it serves.
func serveArmed(tb testing.TB, s setup, dir string, w window) (*server, started) {
	tb.Helper()

	self, err := os.Executable()
	require.NoError(tb, err)

	env := append(s.env(dir), shardEnv+"=1")

	if w.point != "" && w.point != killAnywhere {
		env = append(env,
			killAtEnv+"="+w.point,
			killNthEnv+"="+strconv.Itoa(w.nth),
			killLingerEnv+"="+strconv.FormatInt(w.linger.Microseconds(), 10),
		)
	}

	return serveCommand(tb, func(ctx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(ctx, self)
		cmd.Env = env

		return cmd
	})
}

// end kills the process in the window it was armed for, and waits for it. It returns where the
// process died: the window's point, or killAnywhere when the test killed it from outside, either
// because that is the window or because the process did not reach its point in time.
func (s *server) end(w window) string {
	s.t.Helper()

	if w.point == killAnywhere {
		s.kill()

		return killAnywhere
	}

	require.NoError(s.t, s.cmd.Process.Signal(syscall.SIGUSR1))

	select {
	case <-s.exited:
		s.requireKilled()

		return w.point
	case <-time.After(w.patience):
	}

	// The point did not come: no tick aborted, say. The process may still die by itself between
	// here and the signal, which is then sent to a process that has gone.
	_ = s.cmd.Process.Kill()

	s.requireKilled()

	return killAnywhere
}
