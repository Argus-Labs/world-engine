package host

import (
	"io"
	"time"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// RunMain is Main without the process: it takes the arguments and the options Main would read
// from the command line and the environment, and returns the exit code.
func RunMain(args []string, stdout, stderr io.Writer, opts Options, mods ...cardinal.ModuleDef) int {
	return run(args, stdout, stderr, func() Options { return opts }, mods)
}

// ResetRegistry forgets what Wire and Configure registered.
func ResetRegistry() {
	global.mu.Lock()
	defer global.mu.Unlock()

	global.lock, global.codecs, global.configure = "", nil, nil
}

// StartPaused makes a host that is not being served yet start its tick loop paused, as the debug
// service's Pause leaves it, before its first tick: a test's way to decide every tick the shard
// runs. A Pause that is sent to a host that serves finds it some ticks on.
func (h *Host) StartPaused() {
	h.loop.paused = true
}

// Ticker returns a function that runs one tick boundary of a host that is not being served, on the
// caller's goroutine, as the tick loop would: a benchmark's way to run the loop's own work without
// its clock. The links are not told that the shard recovered.
func (h *Host) Ticker() func() {
	h.loop.ends = make([]int, len(h.opts.Links))
	h.loop.durable = h.journal.Durable()
	h.observer.live = true

	return func() { h.boundary(time.Hour) }
}

// SessionsDrain returns how long a clean shutdown under opts writes the sessions their queues
// before it cuts off the ones still writing.
func SessionsDrain(opts Options) time.Duration {
	budget := opts.shutdownBudget()

	return budget.drain - budget.teardown
}
