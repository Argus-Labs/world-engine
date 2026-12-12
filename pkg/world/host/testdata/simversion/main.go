// Command simversion is a game with one command, for the host's test of the history a rebuilt
// binary may recover (TestABuildRefusesHistoryAnotherBuildLogged). Built plainly it is build A.
// Built with -tags simversion_b it is build B, whose one change is what its system answers the
// command with: the two builds compute the same states, so no digest tells them apart.
//
// With FIXTURE_COLLECT=kill it sends the command once, through a link, prints the answer and the
// tick, and kills itself with SIGKILL as soon as that tick is durable: a crash that leaves
// history after the last snapshot.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/host"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// Collect is the game's one command.
type Collect struct{}

// Collecting answers every Collect with the build's refusal.
type Collecting struct {
	Collects world.Cmds[Collect]
}

// Run implements the system.
func (s Collecting) Run(world.Tick) {
	s.Collects.Each(func(world.Cmd[Collect]) error { return world.Reject(refusal) })
}

// collector is a link that sends one Collect and, once its tick is durable, kills the process.
type collector struct {
	sent bool
	tick world.TickNum
}

func (c *collector) Recovered(*world.Shard, uint64, world.TickNum) error { return nil }

func (c *collector) Admit(dst []world.Input) []world.Input {
	if c.sent {
		return dst
	}

	c.sent = true

	return append(dst, world.Input{Sender: world.PlayerIdentity("lee"), Seq: 1, Body: Collect{}})
}

func (c *collector) Committed(res *world.TickResult, replies []world.Reply) {
	for _, reply := range replies {
		c.tick = res.Tick
		fmt.Printf("collected tick=%d code=%s message=%q\n", res.Tick, reply.Code, reply.Message)
	}
}

func (c *collector) Durable(through world.TickNum) {
	if c.tick == 0 || through < c.tick {
		return
	}

	fmt.Printf("durable through=%d\n", through)
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	select {}
}

func (c *collector) Close(context.Context) error { return nil }

func main() {
	// The test caps the fixture's memory for real: past the cap an allocation fails, and the
	// fixture dies instead of taking the machine's memory.
	if limit, err := strconv.ParseUint(os.Getenv("FIXTURE_MEMORY_LIMIT"), 10, 64); err == nil {
		if err := syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: limit, Max: limit}); err != nil {
			fmt.Fprintln(os.Stderr, "cap the memory:", err)
			os.Exit(host.ExitUsage)
		}
	}

	mods := []world.ModuleDef{world.Module("fixture", world.Command[Collect](), world.System[Collecting]())}

	shard, err := world.NewShard(world.ShardOptions{}, mods...)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(host.ExitUsage)
	}

	schema, err := wire.Reflect(shard.Schema())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(host.ExitUsage)
	}

	host.Wire(string(wire.NewLock(schema).Format()))
	host.Configure(func(opts *host.Options) {
		opts.Listen = "127.0.0.1:0"

		if os.Getenv("FIXTURE_COLLECT") == "kill" {
			opts.Links = append(opts.Links, &collector{})
		}
	})

	// The test holds the other end of stdin for as long as it runs: a fixture whose test has gone
	// has nobody to serve.
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)

		os.Exit(host.ExitFailed)
	}()

	host.Main(mods...)
}
