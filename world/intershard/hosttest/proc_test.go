package hosttest_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/require"
)

// waitLimit is how long a test waits for something a child, the broker or the disk has to do:
// three minutes, or the duration in ISC_HOSTTEST_WAIT. The machine these tests share is often
// loaded several times over, so it is generous; nothing waits this long when things work. A run
// that is expected to fail, against a mutant say, sets it short.
var waitLimit = sync.OnceValue(func() time.Duration {
	if limit, err := time.ParseDuration(os.Getenv("ISC_HOSTTEST_WAIT")); err == nil && limit > 0 {
		return limit
	}

	return 3 * time.Minute
})

// tailLines is how many lines of a child's output a test keeps, for when it fails.
const tailLines = 200

// tail keeps the last lines of a child's output, and shows each line to whoever wants it.
type tail struct {
	onLine func(string)

	mu      sync.Mutex
	partial []byte
	lines   []string
}

func (l *tail) Write(p []byte) (int, error) {
	var whole []string

	l.mu.Lock()
	l.partial = append(l.partial, p...)

	for {
		end := bytes.IndexByte(l.partial, '\n')
		if end < 0 {
			break
		}

		whole = append(whole, string(l.partial[:end]))
		l.partial = l.partial[end+1:]
	}

	l.lines = append(l.lines, whole...)
	if len(l.lines) > 2*tailLines {
		l.lines = append(l.lines[:0], l.lines[len(l.lines)-tailLines:]...)
	}

	l.mu.Unlock()

	if l.onLine != nil {
		for _, line := range whole {
			l.onLine(line)
		}
	}

	return len(p), nil
}

func (l *tail) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	lines := l.lines
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}

	return strings.Join(lines, "\n")
}

// contains reports whether a line of the output kept holds text.
func (l *tail) contains(text string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, line := range l.lines {
		if strings.Contains(line, text) {
			return true
		}
	}

	return false
}

// proc is a child process: this test binary, run as something else.
type proc struct {
	t     testing.TB
	name  string
	cmd   *exec.Cmd
	stdin io.WriteCloser
	logs  *tail

	// expected is set once the test has asked for the process's end, by any means.
	expected atomic.Bool
	// reported is closed when every report the process wrote has been handled, which is after
	// its end.
	reported chan struct{}
	exited   chan struct{}
	err      error
}

// procHooks is what a test does with what a child says.
type procHooks struct {
	// report takes each report the child writes.
	report func(report)
	// line takes each line of the child's output.
	line func(string)
	// died is called when the child ends before the test asked it to.
	died func(p *proc)
	// doomed says that the child is started to end by itself.
	doomed bool
}

// spawn starts the test binary as a child. Nothing of the test's own environment reaches it: it
// gets env and nothing else. It is killed when the test ends, however the test ends, and it ends
// by itself when this process does, because its standard input then closes.
func spawn(tb testing.TB, name string, env, args []string, hooks procHooks) *proc {
	tb.Helper()

	exe, err := os.Executable()
	require.NoError(tb, err)

	reports, reportsEnd, err := os.Pipe()
	require.NoError(tb, err)

	p := &proc{
		t: tb, name: name, logs: &tail{onLine: hooks.line},
		reported: make(chan struct{}), exited: make(chan struct{}),
	}
	p.expected.Store(hooks.doomed)

	// The test's context ends before its cleanups run, and kills the child.
	p.cmd = exec.CommandContext(tb.Context(), exe, args...)
	p.cmd.Env = env
	p.cmd.Stdout, p.cmd.Stderr = p.logs, p.logs
	p.cmd.ExtraFiles = []*os.File{reportsEnd}

	p.stdin, err = p.cmd.StdinPipe()
	require.NoError(tb, err)

	require.NoError(tb, p.cmd.Start())
	require.NoError(tb, reportsEnd.Close())

	go func() {
		defer close(p.reported)
		defer reports.Close()

		scanner := bufio.NewScanner(reports)
		scanner.Buffer(make([]byte, 64<<10), 4<<20)

		for scanner.Scan() {
			var r report
			if err := json.Unmarshal(scanner.Bytes(), &r); err == nil && hooks.report != nil {
				hooks.report(r)
			}
		}
	}()

	go func() {
		p.err = p.cmd.Wait()

		close(p.exited)

		if !p.expected.Load() && hooks.died != nil {
			hooks.died(p)
		}
	}()

	tb.Cleanup(func() {
		p.expected.Store(true)

		_ = p.cmd.Process.Kill()

		<-p.exited
		<-p.reported

		if tb.Failed() {
			tb.Logf("the output of %s (pid %d):\n%s", name, p.cmd.Process.Pid, p.logs.text())
		}
	})

	return p
}

// orderf writes one line to the child's standard input.
func (p *proc) orderf(format string, args ...any) {
	_, _ = fmt.Fprintf(p.stdin, format+"\n", args...)
}

// gone reports whether the process has ended and everything it reported has been handled.
func (p *proc) gone() bool {
	select {
	case <-p.exited:
	default:
		return false
	}

	select {
	case <-p.reported:
		return true
	default:
		return false
	}
}

// wait waits for the process to end and returns what it ended with.
func (p *proc) wait() error {
	p.t.Helper()

	select {
	case <-p.exited:
	case <-time.After(waitLimit()):
		require.FailNow(p.t, "a child did not end", "%s (pid %d)", p.name, p.cmd.Process.Pid)
	}

	select {
	case <-p.reported:
	case <-time.After(waitLimit()):
		require.FailNow(p.t, "a child's reports did not end", "%s", p.name)
	}

	return p.err
}

// kill kills the process from outside, with SIGKILL, and waits for its end.
func (p *proc) kill() {
	p.t.Helper()

	p.expected.Store(true)

	require.NoError(p.t, p.cmd.Process.Kill())
	p.requireKilled()
}

// requireKilled waits for the process to end and asserts that SIGKILL ended it.
func (p *proc) requireKilled() {
	p.t.Helper()

	var exit *exec.ExitError

	require.ErrorAs(p.t, p.wait(), &exit, "%s", p.name)

	status, ok := exit.Sys().(syscall.WaitStatus)
	require.True(p.t, ok)
	require.True(p.t, status.Signaled() && status.Signal() == syscall.SIGKILL,
		"%s was not ended by SIGKILL: %v\n%s", p.name, exit, p.logs.text())
}

// describe says how an ended process ended.
func (p *proc) describe() string {
	if exit, ok := errors.AsType[*exec.ExitError](p.err); ok {
		return exit.String()
	}

	if p.err != nil {
		return p.err.Error()
	}

	return "exit status 0"
}

// -------------------------------------------------------------------------------------------------
// The broker
// -------------------------------------------------------------------------------------------------

// broker is the embedded NATS server, in a process of its own so that it can be killed as a
// broker is: with its store on disk and its port kept across its lives.
type broker struct {
	t   testing.TB
	dir string
	// died, when set, is told of a broker process that ended before the test asked it to.
	died func(p *proc)

	mu   sync.Mutex
	port int
	p    *proc
}

func startBroker(tb testing.TB) *broker {
	tb.Helper()

	b := &broker{t: tb, dir: tb.TempDir(), port: -1}
	b.start()

	return b
}

// start starts a broker process on the store directory, on the port the last one had.
func (b *broker) start() {
	b.t.Helper()

	// The port is free again once the last process has gone. Should something else on this
	// machine have taken it meanwhile, the broker says so by ending, and is tried again.
	const attempts = 5

	var p *proc

	for range attempts {
		var ok bool
		if p, ok = b.try(); ok {
			return
		}
	}

	require.FailNow(b.t, "the broker did not start", "%s\n%s", p.describe(), p.logs.text())
}

// try starts a broker process and reports whether it is ready.
func (b *broker) try() (*proc, bool) {
	b.t.Helper()

	ready := make(chan int, 1)

	// up is set once the broker was ready: one that ends before that is tried again, here.
	var up atomic.Bool

	b.mu.Lock()
	port := b.port
	b.mu.Unlock()

	p := spawn(b.t, "broker", []string{
		envChild + "=" + childBroker,
		envBrokerPort + "=" + strconv.Itoa(port),
		envBrokerDir + "=" + b.dir,
	}, nil, procHooks{
		report: func(r report) {
			if r.Ev == evBroker {
				up.Store(true)

				ready <- r.Port
			}
		},
		died: func(p *proc) {
			if up.Load() && b.died != nil {
				b.died(p)
			}
		},
	})

	select {
	case port = <-ready:
	case <-p.exited:
		return p, false
	case <-time.After(waitLimit()):
		require.FailNow(b.t, "the broker did not start", "%s", p.logs.text())
	}

	b.mu.Lock()
	b.port, b.p = port, p
	b.mu.Unlock()

	return p, true
}

func (b *broker) url() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return "nats://127.0.0.1:" + strconv.Itoa(b.port)
}

// stop shuts the broker down cleanly.
func (b *broker) stop() {
	b.t.Helper()

	b.p.expected.Store(true)

	require.NoError(b.t, b.p.stdin.Close())
	require.NoError(b.t, b.p.wait(), "the broker did not stop cleanly\n%s", b.p.logs.text())
}

// kill kills the broker's process.
func (b *broker) kill() {
	b.t.Helper()

	b.p.kill()
}
