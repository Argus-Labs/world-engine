package intershard_test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/intershard"
)

// chaos says what a random run may do to which shard.
type chaos struct {
	// posts lists the nodes that post, and crashes the nodes that crash.
	posts   []*node
	crashes []*node
	steps   int
	// restarts allows the broker to be restarted.
	restarts bool
}

// seedCount returns how many seeds a random test runs: a few in the ordinary suite, and as many
// as ISC_SEEDS says in a stress run.
func seedCount(t *testing.T, ordinary int) int {
	t.Helper()

	text := os.Getenv("ISC_SEEDS")
	if text == "" {
		return ordinary
	}

	n, err := strconv.Atoi(text)
	require.NoError(t, err)

	return n
}

// runChaos drives two shards through a seeded schedule of ticks, posts, withheld syncs, pauses
// and crashes, and then lets everything settle. The schedule is the seed's; when the link's
// goroutines and the broker act between its steps is not, so every run of a seed is another
// interleaving of the same schedule, and the invariant has to hold in all of them:
//
//	every message posted in the history that survived was applied exactly once, in order, and
//	the outboxes drain.
//
// The kill points are the steps of the schedule. A crash can follow a tick whose durability was
// never reported (W1, W3), a report after which the publishers and the acknowledger had time to
// work or had none (W2, W4), and a stretch of ticks the storage had not synced, which a machine
// crash takes back and a process crash keeps.
func runChaos(t *testing.T, seed uint64, east, west *node, c chaos) {
	t.Helper()

	js := east.broker.admin(t)
	r := rand.New(rand.NewPCG(seed, 0x15c))
	nonce := uint64(1)
	other := map[*node]*node{east: west, west: east}
	nodes := []*node{east, west}

	crashes := 0

	for range c.steps {
		n := nodes[r.IntN(len(nodes))]

		switch x := r.IntN(100); {
		case x < 55:
			var in []world.Input

			if slices.Contains(c.posts, n) && r.IntN(2) == 0 {
				count := 1 + r.Uint32N(3)
				in = append(in, n.send(other[n], count, nonce))
				nonce += uint64(count)
			}

			n.tick(in...)

			// A host reports durability at every tick boundary. Leaving the report out now and
			// then puts a crash between a tick and its report.
			if r.IntN(4) != 0 {
				n.durable()
			}
		case x < 63:
			n.storage.hold()
		case x < 73:
			n.storage.release()
		case x < 80:
			if !n.storage.isHeld() {
				n.sync()
				n.durable()
			}
		case x < 89:
			// Time for the publishers, the reader, the acknowledger and the broker.
			time.Sleep(time.Duration(r.IntN(2000)) * time.Microsecond)
		case x < 99:
			victim := c.crashes[r.IntN(len(c.crashes))]

			kind := machineCrash
			if r.IntN(2) == 0 {
				kind = processCrash
			}

			victim.crash(kind)
			victim.start()

			crashes++
		default:
			if c.restarts {
				east.broker.restart()
			}
		}
	}

	east.storage.release()
	west.storage.release()

	pump(t, func() bool { return settled(t, js, east, west) && settled(t, js, west, east) },
		fmt.Sprintf("seed %d to settle after %d crashes", seed, crashes), east, west)

	for _, n := range c.posts {
		requireCorrespondence(t, n, other[n])
		require.Zero(t, n.outbox())
		require.Zero(t, n.link.Stats().DeadLetters+other[n].link.Stats().DeadLetters)
	}

	require.Positive(t, crashes)

	t.Logf("seed %d: %d crashes, %d messages applied east to west and %d west to east",
		seed, crashes, west.gotFrom(east).Count, east.gotFrom(west).Count)
}

// chaosPair returns two shards set up to make the windows likely: snapshots every few ticks, so
// that recoveries start from snapshots taken after messages were applied; a duplicate window
// that has usually passed, so that republished messages are stored again; a small budget, so
// that a tick takes part of what waits; and a short patience at the broker, so that readers
// lose their place.
func chaosPair(t *testing.T) (*node, *node) {
	t.Helper()

	b := startBroker(t)

	tune := func(o *intershard.Options) {
		o.Duplicates = shortWindow
		o.MaxInboundPerTick = 3
		o.MaxAcksPerTick = 4
		o.AckWait = 2 * time.Second
	}

	east := newNode(t, b, "world.east", mail{})
	west := newNode(t, b, "world.west", mail{west: true})

	for _, n := range []*node{east, west} {
		n.every, n.tune = 8, tune
		n.start()
	}

	return east, west
}

// TestRandomReceiverCrashes crashes only the receiver, which never posts. What fails here fails
// on the receiving side alone: the session, the marks or the broker acknowledgements.
func TestRandomReceiverCrashes(t *testing.T) {
	t.Parallel()

	for seed := range seedCount(t, 12) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()

			east, west := chaosPair(t)

			runChaos(t, uint64(seed), east, west, chaos{
				posts: []*node{east}, crashes: []*node{west}, steps: 400, restarts: seed%4 == 0,
			})

			require.Positive(t, east.sentTo(west).Count)
		})
	}
}

// TestRandomCrashes is exit criterion 6: both shards post, and both crash, so a recovery replays
// acknowledgements out of the outbox as well as messages into the shard.
func TestRandomCrashes(t *testing.T) {
	t.Parallel()

	for seed := range seedCount(t, 12) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()

			east, west := chaosPair(t)

			runChaos(t, uint64(seed), east, west, chaos{
				posts: []*node{east, west}, crashes: []*node{east, west}, steps: 400, restarts: seed%4 == 0,
			})

			require.Positive(t, east.sentTo(west).Count+west.sentTo(east).Count)
		})
	}
}
