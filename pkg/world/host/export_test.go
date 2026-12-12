package host

import (
	"context"
	"io"
	"reflect"
	"time"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
)

// RunMain is Main without the process: it takes the arguments and the options Main would read
// from the command line and the environment, and returns the exit code.
func RunMain(args []string, stdout, stderr io.Writer, opts Options, mods ...world.ModuleDef) int {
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

// Durable returns the tick through which the host's journal is durable: what a process started
// on the journal directory as it is now would find, at least. The tick loop reads it, between two
// ticks: no other goroutine may ask the journal.
func (h *Host) Durable(ctx context.Context) (world.TickNum, error) {
	var tick world.TickNum

	err := h.between(ctx, func() { tick = h.journal.Durable() })

	return tick, err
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

// TickRate returns the tick rate the host runs at, its default filled in.
func (h *Host) TickRate() int {
	return h.opts.TickRate
}

// Between runs f on the tick loop's goroutine, between two ticks, and waits for it.
func (h *Host) Between(ctx context.Context, f func()) error {
	return h.between(ctx, f)
}

// Released returns the watermark the tick loop last let go of: the sessions have been handed the
// held replies of every tick up to it. Call it on the loop's goroutine, from Between.
func (h *Host) Released() world.TickNum {
	return h.loop.durable
}

// Normalized returns opts with the defaults New fills in, or the error New would refuse them with.
func Normalized(opts Options) (Options, error) {
	err := opts.normalize()

	return opts, err
}

// State runs read on the tick loop's goroutine, between two ticks, with the shard, and waits for
// it: a test's way to read the state of a shard being served.
func (h *Host) State(ctx context.Context, read func(shard *world.Shard)) error {
	return h.between(ctx, func() { read(h.shard) })
}

// CallLinkService calls the link service of a host directly, without its listener: a test's way
// to reach it after the listener has closed.
func CallLinkService(h *Host, call func(worldv2connect.LinkServiceHandler) error) error {
	return call(&linkService{host: h, links: h.opts.operable()})
}

// EnvKeys returns the WORLD_* variables the host reads, in the order its options declare them.
func EnvKeys() []string {
	var keys []string

	for field := range reflect.TypeFor[envOptions]().Fields() {
		keys = append(keys, field.Tag.Get("env"))
	}

	return keys
}

// RenamedEnv is renamedEnv: what the host reports of the CARDINAL_* variables a lookup finds.
func RenamedEnv(lookup func(string) (string, bool)) error {
	return renamedEnv(lookup)
}
