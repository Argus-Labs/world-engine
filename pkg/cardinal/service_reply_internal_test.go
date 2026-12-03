package cardinal

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/telemetry"
	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -------------------------------------------------------------------------------------------------
// SendCommandWithReply TOCTOU regression tests
// -------------------------------------------------------------------------------------------------
// SendCommandWithReply must register its reply waiter BEFORE enqueuing the command. Enqueueing
// first opens a window in which the tick loop can drain the command, emit the reply, and look up
// replyWaiters before the waiter exists — dropping the reply and deadlocking the client until its
// context times out.
//
// The first test deterministically reproduces the worst-case interleaving (a tick that fires the
// instant the command becomes eligible) by injecting an inline tick into the command queue's
// Enqueue; the buggy ordering hangs/fails, the fixed ordering delivers the reply. The second test
// exercises the real handler against a live tick loop with concurrent callers and per-call unique
// event names so a dropped reply cannot be masked by another caller's reply.
// -------------------------------------------------------------------------------------------------

const (
	scwrReplyTimeout         = 2 * time.Second
	scwrStressPerCallTimeout = 2 * time.Second
	scwrStressTickRate       = 1000.0
	scwrStressSnapshotRate   = 1000
	scwrStressWorkers        = 8
	scwrStressCallsPerWorker = 250
	scwrStressRunStopTimeout = 5 * time.Second
	scwrCommandName          = "scwr_reply_command"
	scwrEventNamePrefix      = "scwr_reply_event_"
)

// replyCommand is a self-contained command payload whose reply carries a unique ReplyID so each
// SendCommandWithReply caller can wait on a distinct event name. Unique names prevent the reply
// fan-out (publishDefaultEvent sends every event to every waiter registered for that name) from
// masking a dropped reply with another caller's reply reaching the waiter late.
type replyCommand struct {
	ReplyID uint64
	Value   int64
}

func (replyCommand) Name() string { return scwrCommandName }

// replyEvent echoes the command's ReplyID. Its Name() is per-instance (encodes ReplyID), so each
// caller waits on a distinct event — a dropped reply cannot be masked by another caller's reply
// reaching the waiter.
type replyEvent struct {
	ReplyID uint64
	Value   int64
}

func (e replyEvent) Name() string {
	return scwrEventNamePrefix + strconv.FormatUint(e.ReplyID, 10)
}

func (replyEvent) UnmarshalWire(b []byte) (any, error) {
	var e replyEvent

	err := deserializeValue(b, &e)

	return e, err
}

// replySystem drains replyCommand inputs every tick and broadcasts a replyEvent echoing each
// command's ReplyID/Value — mirroring how a real game system emits a reply to SendCommandWithReply.
type replySystem struct {
	cmds   Command[replyCommand]
	events Event[replyEvent]
}

func (s *replySystem) Run(_ *World) {
	for ctx := range s.cmds.All() {
		s.events.Broadcast(replyEvent{ReplyID: ctx.Payload.ReplyID, Value: ctx.Payload.Value})
	}
}

// tickingReplyQueue wraps a real command queue and, after a successful Enqueue, synchronously runs
// an injected "tick". This deterministically reproduces the worst-case enqueue-then-tick
// interleaving: a tick that fires the instant the command becomes eligible (before Enqueue returns
// to the caller). If SendCommandWithReply registered its waiter before Enqueue (the fix), the tick
// finds it and delivers the reply; otherwise (the bug) the reply is dropped and the client blocks
// until its context times out.
type tickingReplyQueue struct {
	commandQueue

	tick func()
}

func (q *tickingReplyQueue) enqueue(ctx context.Context, cmd *iscv1.Command, sender commandSender) error {
	if err := q.commandQueue.enqueue(ctx, cmd, sender); err != nil {
		return err
	}

	q.tick()

	return nil
}

// failingQueue rejects every Enqueue, used to verify the deferred removeReplyWaiter cleans up the
// waiter on the Enqueue error path (no leak, and no dropped reply since nothing is processed before
// the failure).
type failingQueue struct {
	commandQueue
}

func (q *failingQueue) enqueue(context.Context, *iscv1.Command, commandSender) error {
	return eris.New("simulated enqueue failure")
}

// admitQueued is the start of a tick: drain the queued commands and admit them, which arms their
// reply waiters.
func admitQueued(w *World) {
	w.commands.drain()
	w.admitCommands()
}

// scwrAuthCtx returns parent bound to the given player, the way authn.SetInfo does for a real
// authenticated request. SendCommandWithReply reads the player via PlayerFromContext and uses the
// context's Done channel as its reply-deadline, so the parent must carry the timeout.
func scwrAuthCtx(parent context.Context, playerID PlayerID) context.Context {
	return authn.SetInfo(parent, &Player{ID: playerID})
}

// newSCWRFixture builds a bare World whose KindDefault event handler is publishDefaultEvent, with
// the provided command queue registered under the simple_command name. The handler is exercised
// directly (no HTTP server), so the service is created but not initialized.
func newSCWRFixture(
	t *testing.T,
	prng *rand.Rand,
	queueFn func(*World) commandQueue,
) (*service, *World) {
	t.Helper()

	w := &World{
		state:        newECSState(),
		systemEvents: newSystemEventManager(),
		commands:     newCommandManager(),
		events:       newEventManager(1024),
		address:      RandServiceAddress(prng),
		tel: telemetry.Telemetry{
			Logger: zerolog.Nop(),
		},
	}
	svc := newService(w, AuthModeDev, "")
	svc.registerCommandHandler(testutils.SimpleCommand{}.Name())
	w.service = svc
	w.events.registerHandler(eventKindDefault, svc.publishDefaultEvent)
	_, err := w.commands.register(testutils.SimpleCommand{}.Name(), queueFn(w))
	require.NoError(t, err)

	return svc, w
}

func TestService_SendCommandWithReply_WaiterRegisteredBeforeEnqueue(t *testing.T) {
	t.Parallel()

	t.Run("reply delivered when tick races enqueue", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		replyValue := prng.Int()

		var dispatchErr error

		ticked := make(chan struct{})

		svc, w := newSCWRFixture(t, prng, func(world *World) commandQueue {
			return &tickingReplyQueue{
				commandQueue: newCommandQueue[testutils.SimpleCommand](),
				tick: func() {
					// Start a tick the moment the command is queued: it drains and admits the
					// command, runs a system that emits the reply, and flushes events. It runs on
					// its own goroutine, as the tick loop does, and may finish before
					// SendCommandWithReply starts waiting.
					reply := encodeTestEvent(t, testutils.SimpleEvent{Value: replyValue})

					go func() {
						defer close(ticked)

						admitQueued(world)
						world.events.enqueue(eventRecord{kind: eventKindDefault, payload: reply})
						dispatchErr = world.events.dispatch(t.Context())
					}()
				},
			}
		})

		userID := testutils.RandString(prng, 8)
		cmdPb := &iscv1.Command{
			Name:    testutils.SimpleCommand{}.Name(),
			Address: w.address,
			Payload: testutils.SimpleCommand{Value: prng.IntN(1_000_000)}.MarshalWire(),
		}

		ctx, cancel := context.WithTimeout(context.Background(), scwrReplyTimeout)
		defer cancel()

		resp, err := svc.SendCommandWithReply(
			scwrAuthCtx(ctx, userID),
			connect.NewRequest(&cardinalv1.SendCommandWithReplyRequest{
				Command:   cmdPb,
				EventName: testutils.SimpleEvent{}.Name(),
			}),
		)
		require.NoError(t, err, "reply should be delivered before the context deadline; a "+
			"timeout indicates the TOCTOU regression (waiter armed after its reply, reply dropped)")
		<-ticked
		require.NoError(t, dispatchErr, "tick dispatch should succeed")
		require.NotNil(t, resp)
		gotEvent := resp.Msg.GetEvent()
		require.Equal(t, testutils.SimpleEvent{}.Name(), gotEvent.GetName())
		decoded, derr := testutils.SimpleEvent{}.UnmarshalWire(gotEvent.GetPayload())
		require.NoError(t, derr)
		assert.Equal(t, testutils.SimpleEvent{Value: replyValue}, decoded)
	})

	t.Run("enqueue failure removes waiter without leak", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		svc, w := newSCWRFixture(t, prng, func(*World) commandQueue {
			return &failingQueue{commandQueue: newCommandQueue[testutils.SimpleCommand]()}
		})

		eventName := testutils.SimpleEvent{}.Name()
		userID := testutils.RandString(prng, 8)
		cmdPb := &iscv1.Command{
			Name:    testutils.SimpleCommand{}.Name(),
			Address: w.address,
			Payload: testutils.SimpleCommand{Value: 42}.MarshalWire(),
		}

		ctx, cancel := context.WithTimeout(context.Background(), scwrReplyTimeout)
		defer cancel()

		_, err := svc.SendCommandWithReply(
			scwrAuthCtx(ctx, userID),
			connect.NewRequest(&cardinalv1.SendCommandWithReplyRequest{
				Command:   cmdPb,
				EventName: eventName,
			}),
		)
		require.Error(t, err)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

		// The deferred removeReplyWaiter must have cleaned up the waiter registered before the
		// failed Enqueue; otherwise waiters accumulate on every failing call (a leak).
		svc.mu.RLock()
		defer svc.mu.RUnlock()

		assert.Empty(t, svc.replyWaiters, "reply waiter leaked after enqueue failure")
	})
}

// TestService_SendCommandWithReply_ReplyDeliveredUnderHotTickLoop exercises the real handler
// against a live tick loop with concurrent callers. Each caller waits on a unique event name
// (encoded by ReplyID), so a dropped reply cannot be masked by another caller's reply reaching
// the waiter late. With the fix, every reply is delivered and round-trips to the matching
// ReplyID/Value. Before the fix, replies dropped by the enqueue-before-waiter race surface as
// context-deadline losses.
func TestService_SendCommandWithReply_ReplyDeliveredUnderHotTickLoop(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)
	w := newSCWRWorld(t, prng)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() { runDone <- w.run(ctx) }()

	t.Cleanup(func() {
		cancel()

		select {
		case err := <-runDone:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("world.run returned unexpected error: %v", err)
			}
		case <-time.After(scwrStressRunStopTimeout):
			t.Errorf("world.run did not stop within %s", scwrStressRunStopTimeout)
		}
	})

	var (
		wg         sync.WaitGroup
		losses     atomic.Int64
		mismatches atomic.Int64
	)

	totalCalls := scwrStressWorkers * scwrStressCallsPerWorker
	wg.Add(scwrStressWorkers)

	for worker := range scwrStressWorkers {
		go func() {
			defer wg.Done()

			for i := range scwrStressCallsPerWorker {
				replyID := uint64(worker)*uint64(scwrStressCallsPerWorker) + uint64(i)
				value := int64(replyID)
				eventName := scwrEventNamePrefix + strconv.FormatUint(replyID, 10)

				payload, err := serializeValue(replyCommand{ReplyID: replyID, Value: value})
				if err != nil {
					t.Errorf("serialize command: %v", err)
					return
				}

				cmdPb := &iscv1.Command{
					Name:    scwrCommandName,
					Address: w.address,
					Payload: payload,
				}
				callCtx, callCancel := context.WithTimeout(context.Background(), scwrStressPerCallTimeout)
				resp, callErr := w.service.SendCommandWithReply(
					scwrAuthCtx(callCtx, "stress-user"),
					connect.NewRequest(&cardinalv1.SendCommandWithReplyRequest{
						Command:   cmdPb,
						EventName: eventName,
					}),
				)

				callCancel()

				if callErr != nil {
					losses.Add(1)
					continue
				}

				decoded, derr := replyEvent{}.UnmarshalWire(resp.Msg.GetEvent().GetPayload())
				if derr != nil {
					mismatches.Add(1)
					continue
				}

				re, ok := decoded.(replyEvent)
				if !ok || re.ReplyID != replyID || re.Value != value {
					mismatches.Add(1)
				}
			}
		}()
	}

	wg.Wait()

	require.Zero(t, losses.Load(), "%d/%d replies were lost (context deadline) under the hot "+
		"tick loop — indicates the TOCTOU regression (waiter registered after enqueue)",
		losses.Load(), totalCalls)
	require.Zero(t, mismatches.Load(), "%d/%d replies did not round-trip to the matching "+
		"ReplyID/Value — reply routing is corrupted", mismatches.Load(), totalCalls)
}

// newSCWRWorld builds a bare World with a Nop snapshot store (so w.run can restore/persist) and a
// hot tick loop, registers the replySystem, and wires publishDefaultEvent as the KindDefault
// handler. The service is created but not initialized — the handler is exercised directly.
func newSCWRWorld(t *testing.T, prng *rand.Rand) *World {
	t.Helper()

	nopStorage := snapshot.NewNopStorage()
	w := &World{
		state:           newECSState(),
		systemEvents:    newSystemEventManager(),
		commands:        newCommandManager(),
		events:          newEventManager(1024),
		address:         RandServiceAddress(prng),
		options:         WorldOptions{TickRate: scwrStressTickRate, SnapshotRate: scwrStressSnapshotRate},
		snapshotStorage: nopStorage,
		snapshotWriter:  snapshot.NewSyncWriter(nopStorage, zerolog.Nop()),
		tel: telemetry.Telemetry{
			Logger: zerolog.Nop(),
		},
	}
	w.service = newService(w, AuthModeDev, "")
	w.events.registerHandler(eventKindDefault, w.service.publishDefaultEvent)
	w.events.registerHandler(eventKindInterShardCommand, w.service.publishInterShardCommand)
	cmds := w.RegisterCommand[replyCommand]()
	events := w.RegisterEvent[replyEvent]()

	require.NotPanics(t, func() { w.RegisterSystem(&replySystem{cmds: cmds, events: events}) })

	return w
}

// -------------------------------------------------------------------------------------------------
// SendCommandWithReply reply routing tests
// -------------------------------------------------------------------------------------------------
// Reply waiters are keyed by player and event name, and armed when their command is admitted. A
// targeted reply (w.SendTo) must resolve only the recipient's oldest armed request, so one player
// never receives another player's private reply. A broadcast is visible to every player, so it
// resolves each player's oldest armed request for the event name.
// -------------------------------------------------------------------------------------------------

type scwrResult struct {
	reply any
	err   error
}

// newSCWRRoutingFixture returns a fixture whose command queue signals each successful Enqueue.
// SendCommandWithReply registers its waiter before enqueueing, so a signal means the request is
// waiting for its reply.
func newSCWRRoutingFixture(t *testing.T) (*service, *World, Event[testutils.SimpleEvent], <-chan struct{}) {
	t.Helper()

	waiting := make(chan struct{})
	svc, w := newSCWRFixture(t, testutils.NewRand(t), func(*World) commandQueue {
		return &tickingReplyQueue{
			commandQueue: newCommandQueue[testutils.SimpleCommand](),
			tick:         func() { waiting <- struct{}{} },
		}
	})
	events := w.RegisterEvent[testutils.SimpleEvent]()

	return svc, w, events, waiting
}

// scwrStartRequest sends a SimpleCommand with reply as playerID in the background and returns once
// the request is waiting for its reply. The channel yields the decoded reply or the call's error.
func scwrStartRequest(
	t *testing.T, svc *service, w *World, waiting <-chan struct{}, playerID PlayerID,
) <-chan scwrResult {
	t.Helper()

	results := make(chan scwrResult, 1)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), scwrReplyTimeout)
		defer cancel()

		resp, err := svc.SendCommandWithReply(
			scwrAuthCtx(ctx, playerID),
			connect.NewRequest(&cardinalv1.SendCommandWithReplyRequest{
				Command: &iscv1.Command{
					Name:    testutils.SimpleCommand{}.Name(),
					Address: w.address,
					Payload: testutils.SimpleCommand{}.MarshalWire(),
				},
				EventName: testutils.SimpleEvent{}.Name(),
			}),
		)
		if err != nil {
			results <- scwrResult{err: err}
			return
		}

		reply, err := testutils.SimpleEvent{}.UnmarshalWire(resp.Msg.GetEvent().GetPayload())
		results <- scwrResult{reply: reply, err: err}
	}()

	select {
	case <-waiting:
	case res := <-results:
		require.FailNow(t, "request returned before it was enqueued", "error: %v", res.err)
	}

	return results
}

func TestService_SendCommandWithReply_RoutesReplyByRecipient(t *testing.T) {
	t.Parallel()

	t.Run("targeted reply resolves only the recipient's request", func(t *testing.T) {
		t.Parallel()
		svc, w, events, waiting := newSCWRRoutingFixture(t)
		alice := scwrStartRequest(t, svc, w, waiting, "alice")
		bob := scwrStartRequest(t, svc, w, waiting, "bob")
		admitQueued(w)

		events.SendTo("bob", testutils.SimpleEvent{Value: 2})
		require.NoError(t, w.events.dispatch(t.Context()))

		bobResult := <-bob
		require.NoError(t, bobResult.err)
		assert.Equal(t, testutils.SimpleEvent{Value: 2}, bobResult.reply)

		select {
		case res := <-alice:
			require.FailNow(t, "Bob's reply resolved Alice's request", "result: %+v", res)
		default:
		}

		events.SendTo("alice", testutils.SimpleEvent{Value: 1})
		require.NoError(t, w.events.dispatch(t.Context()))

		aliceResult := <-alice
		require.NoError(t, aliceResult.err)
		assert.Equal(t, testutils.SimpleEvent{Value: 1}, aliceResult.reply)

		// Each request removed its own waiter before returning, leaving no empty map entries behind.
		svc.mu.RLock()
		defer svc.mu.RUnlock()

		assert.Empty(t, svc.replyWaiters)
	})

	t.Run("broadcast resolves each player's admitted request", func(t *testing.T) {
		t.Parallel()
		svc, w, events, waiting := newSCWRRoutingFixture(t)
		alice := scwrStartRequest(t, svc, w, waiting, "alice")
		bob := scwrStartRequest(t, svc, w, waiting, "bob")
		admitQueued(w)

		events.Broadcast(testutils.SimpleEvent{Value: 3})
		require.NoError(t, w.events.dispatch(t.Context()))

		for _, results := range []<-chan scwrResult{alice, bob} {
			res := <-results
			require.NoError(t, res.err)
			assert.Equal(t, testutils.SimpleEvent{Value: 3}, res.reply)
		}
	})
}

// -------------------------------------------------------------------------------------------------
// SendCommandWithReply event name validation tests
// -------------------------------------------------------------------------------------------------
// Event streams subscribe to grouped "<group>.<event>" names, so a client must be able to wait for
// one as a reply. A reply waits for one exact name: wildcards and empty tokens name no event. These
// requests go through the client-facing mux, so the validate interceptor checks them.
// -------------------------------------------------------------------------------------------------

// namedEvent is a reply event whose name comes from the instance, so a test can reply under any name.
type namedEvent struct {
	EventName string
}

func (e namedEvent) Name() string { return e.EventName }

func TestService_SendCommandWithReply_GroupedEventName(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"inventory.updated", "game.inventory.updated"} {
		t.Run("accepts "+name, func(t *testing.T) {
			t.Parallel()
			resp, err := scwrSendThroughMux(t, name)
			require.NoError(t, err)
			assert.Equal(t, name, resp.Msg.GetEvent().GetName())
			// Event streams deliver the reply's message, so its own rules must accept the name too.
			assert.NoError(t, protovalidate.Validate(&iscv1.Event{Name: name, Payload: []byte{1}}))
		})
	}

	for _, name := range []string{
		"inventory.>", "inventory.*", ">", "inventory>updated", "inventory.", ".updated", "inventory..updated",
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			t.Parallel()
			_, err := scwrSendThroughMux(t, name)
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "error: %v", err)
			assert.Error(t, protovalidate.Validate(&iscv1.Event{Name: name, Payload: []byte{1}}))
		})
	}
}

// scwrSendThroughMux sends a SimpleCommand with reply through the client-facing mux, as a real client
// does. Enqueueing the command starts a tick that admits it and replies to the sender with an event
// named eventName.
func scwrSendThroughMux(
	t *testing.T, eventName string,
) (*connect.Response[cardinalv1.SendCommandWithReplyResponse], error) {
	t.Helper()

	const player = "alice"

	svc, w := newSCWRFixture(t, testutils.NewRand(t), func(world *World) commandQueue {
		return &tickingReplyQueue{
			commandQueue: newCommandQueue[testutils.SimpleCommand](),
			tick: func() {
				reply := encodeTestEvent(t, namedEvent{EventName: eventName})

				go func() {
					admitQueued(world)
					world.events.enqueue(eventRecord{kind: eventKindDefault, payload: reply, recipient: player})
					assert.NoError(t, world.events.dispatch(t.Context()))
				}()
			},
		}
	})
	mux, err := svc.newMux(authenticatorDev{}.authenticate)
	require.NoError(t, err)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := cardinalv1connect.NewCardinalServiceClient(server.Client(), server.URL)

	ctx, cancel := context.WithTimeout(t.Context(), scwrReplyTimeout)
	defer cancel()

	req := connect.NewRequest(&cardinalv1.SendCommandWithReplyRequest{
		Command: &iscv1.Command{
			Name:    testutils.SimpleCommand{}.Name(),
			Address: w.address,
			Payload: testutils.SimpleCommand{}.MarshalWire(),
		},
		EventName: eventName,
	})
	req.Header().Set(devPlayerIDHeader, player)

	return client.SendCommandWithReply(ctx, req)
}

// -------------------------------------------------------------------------------------------------
// SendCommandWithReply reply correlation tests
// -------------------------------------------------------------------------------------------------
// A waiter is armed when the tick admits its command, and each reply resolves one armed waiter,
// oldest first. A refused command fails its request at once instead of leaving it to its deadline.
// -------------------------------------------------------------------------------------------------

// Two concurrent requests from one player awaiting the same event name each get one reply, in the
// order their commands were admitted.
func TestService_SendCommandWithReply_ConcurrentRequestsGetTheirOwnReplies(t *testing.T) {
	t.Parallel()

	svc, w, events, waiting := newSCWRRoutingFixture(t)
	first := scwrStartRequest(t, svc, w, waiting, "alice")
	second := scwrStartRequest(t, svc, w, waiting, "alice")
	admitQueued(w)

	events.SendTo("alice", testutils.SimpleEvent{Value: 1}) // The system answers the first command
	require.NoError(t, w.events.dispatch(t.Context()))
	events.SendTo("alice", testutils.SimpleEvent{Value: 2}) // then the second
	require.NoError(t, w.events.dispatch(t.Context()))

	r1, r2 := <-first, <-second
	require.NoError(t, r1.err)
	require.NoError(t, r2.err)
	assert.Equal(t, testutils.SimpleEvent{Value: 1}, r1.reply)
	assert.Equal(t, testutils.SimpleEvent{Value: 2}, r2.reply, "the second request gets the second reply")
}

// An event sent before the request's command was admitted, such as an unrelated broadcast, does not
// resolve the request.
func TestService_SendCommandWithReply_IgnoresEventsBeforeItsCommandIsAdmitted(t *testing.T) {
	t.Parallel()

	svc, w, events, waiting := newSCWRRoutingFixture(t)
	pending := scwrStartRequest(t, svc, w, waiting, "alice")

	events.Broadcast(testutils.SimpleEvent{Value: 99})
	require.NoError(t, w.events.dispatch(t.Context()))
	require.Never(t, func() bool { return len(pending) != 0 }, 50*time.Millisecond, time.Millisecond,
		"a broadcast before the command was admitted resolved the request")

	admitQueued(w)
	events.Broadcast(testutils.SimpleEvent{Value: 100})
	require.NoError(t, w.events.dispatch(t.Context()))

	res := <-pending
	require.NoError(t, res.err)
	assert.Equal(t, testutils.SimpleEvent{Value: 100}, res.reply)
}

type refusedReplyCmd struct {
	Idempotent

	Value int
}

func (refusedReplyCmd) Name() string { return "refused_reply_cmd" }

type refusedShardOnlyCmd struct{ Value int }

func (refusedShardOnlyCmd) Name() string { return "refused_shard_only_cmd" }

type refusedReplyResult struct{ Value int }

func (refusedReplyResult) Name() string { return "refused_reply_result" }

// refusedReplySystem answers every command it sees with a result sent to the command's player.
type refusedReplySystem struct {
	cmds      Command[refusedReplyCmd]
	shardCmds Command[refusedShardOnlyCmd]
	results   Event[refusedReplyResult]
}

func (s *refusedReplySystem) Run(_ *World) {
	for ctx := range s.cmds.All() {
		s.results.SendTo(ctx.PlayerID(), refusedReplyResult{Value: ctx.Payload.Value})
	}

	for ctx := range s.shardCmds.All() {
		if p, ok := ctx.Player(); ok {
			s.results.SendTo(p, refusedReplyResult{Value: ctx.Payload.Value})
		}
	}
}

// newRefusedReplyWorld builds a bare World like newSCWRWorld with an idempotent command and a
// command only shards may send.
func newRefusedReplyWorld(t *testing.T) *World {
	t.Helper()

	return newReplyTestWorld(t, func(w *World) {
		w.RegisterSystem(&refusedReplySystem{
			cmds:      w.RegisterCommand[refusedReplyCmd](),
			shardCmds: w.RegisterCommand[refusedShardOnlyCmd](FromShards),
			results:   w.RegisterEvent[refusedReplyResult](),
		})
	})
}

// newReplyTestWorld builds a bare World like newSCWRWorld, lets register add its commands, events
// and systems, and starts it.
func newReplyTestWorld(t *testing.T, register func(*World)) *World {
	t.Helper()

	nopStorage := snapshot.NewNopStorage()
	w := &World{
		state:           newECSState(),
		systemEvents:    newSystemEventManager(),
		commands:        newCommandManager(),
		events:          newEventManager(1024),
		address:         RandServiceAddress(testutils.NewRand(t)),
		options:         WorldOptions{TickRate: 1, SnapshotRate: 1},
		snapshotStorage: nopStorage,
		snapshotWriter:  snapshot.NewSyncWriter(nopStorage, zerolog.Nop()),
		traceCtx:        context.Background(),
		tel:             telemetry.Telemetry{Logger: zerolog.Nop()},
	}
	w.service = newService(w, AuthModeDev, "")
	w.events.registerHandler(eventKindDefault, w.service.publishDefaultEvent)
	register(w)
	w.Init()

	return w
}

// refusedReplyRequest sends payload with reply as player, ticks the world once the command is
// queued, and returns the call's error and how long it took.
func refusedReplyRequest(t *testing.T, w *World, player PlayerID, payload Named) (time.Duration, error) {
	t.Helper()

	data, err := serializeValue(payload)
	require.NoError(t, err)

	done := make(chan error, 1)
	start := time.Now()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), scwrReplyTimeout)
		defer cancel()

		_, err := w.service.SendCommandWithReply(scwrAuthCtx(ctx, player),
			connect.NewRequest(&cardinalv1.SendCommandWithReplyRequest{
				Command:   &iscv1.Command{Name: payload.Name(), Address: w.address, Payload: data},
				EventName: refusedReplyResult{}.Name(),
			}))
		done <- err
	}()

	require.Eventually(t, func() bool {
		return w.commands.queues[w.commands.catalog[payload.Name()]].len() > 0
	}, time.Second, time.Millisecond)
	w.Tick(time.Unix(int64(w.currentTick.height)+1, 0))

	err = <-done

	return time.Since(start), err
}

// A request whose command is refused fails at once with the reason, rather than waiting out its
// deadline for a reply no system will send.
func TestService_SendCommandWithReply_RefusedCommandFailsAtOnce(t *testing.T) {
	t.Parallel()

	t.Run("rejected by its sender policy", func(t *testing.T) {
		t.Parallel()
		w := newRefusedReplyWorld(t)

		took, err := refusedReplyRequest(t, w, "bob", refusedShardOnlyCmd{Value: 1})
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "error: %v", err)
		assert.Contains(t, err.Error(), string(ShardOnly))
		assert.Less(t, took, scwrReplyTimeout/2)
	})

	t.Run("repeat of an admitted command ID", func(t *testing.T) {
		t.Parallel()
		w := newRefusedReplyWorld(t)
		cmd := refusedReplyCmd{CommandID: 7, Value: 42}

		_, err := refusedReplyRequest(t, w, "alice", cmd)
		require.NoError(t, err, "the first request is answered")

		took, err := refusedReplyRequest(t, w, "alice", cmd)
		assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(err), "error: %v", err)
		assert.Less(t, took, scwrReplyTimeout/2)
	})
}

// A request that returned before its command was admitted leaves nothing behind: the tick that
// admits the command does not arm the abandoned waiter, so it cannot take a later request's reply.
func TestService_SendCommandWithReply_AbandonedRequestIsNotArmed(t *testing.T) {
	t.Parallel()

	svc, w, events, waiting := newSCWRRoutingFixture(t)

	abandonedCtx, abandon := context.WithCancel(context.Background())
	abandoned := make(chan error, 1)

	go func() {
		_, err := svc.SendCommandWithReply(scwrAuthCtx(abandonedCtx, "alice"),
			connect.NewRequest(&cardinalv1.SendCommandWithReplyRequest{
				Command: &iscv1.Command{
					Name:    testutils.SimpleCommand{}.Name(),
					Address: w.address,
					Payload: testutils.SimpleCommand{}.MarshalWire(),
				},
				EventName: testutils.SimpleEvent{}.Name(),
			}))
		abandoned <- err
	}()

	<-waiting
	abandon()
	require.Equal(t, connect.CodeCanceled, connect.CodeOf(<-abandoned))

	live := scwrStartRequest(t, svc, w, waiting, "alice")
	admitQueued(w) // Admits both commands, the abandoned one first

	events.SendTo("alice", testutils.SimpleEvent{Value: 1})
	require.NoError(t, w.events.dispatch(t.Context()))

	res := <-live
	require.NoError(t, res.err)
	assert.Equal(t, testutils.SimpleEvent{Value: 1}, res.reply, "the live request gets the reply")

	svc.mu.RLock()
	defer svc.mu.RUnlock()

	assert.Empty(t, svc.replyWaiters, "no waiter is left armed")
}

// -------------------------------------------------------------------------------------------------
// Command-scoped reply tests
// -------------------------------------------------------------------------------------------------
// CommandContext.Reply answers the request that sent that command and no other. A request that
// omits event_name waits only for its command's Reply, and fails when the tick that admits its
// command ends without one.
// -------------------------------------------------------------------------------------------------

type directReplyCmd struct {
	Value          int
	Skip           bool // The system sends no reply
	BroadcastFirst bool // The system broadcasts a same-name event before replying
	UseSendTo      bool // The system replies with SendTo instead of Reply
	Twice          bool // The system replies a second time
}

func (directReplyCmd) Name() string { return "direct_reply_cmd" }

type directReplyResult struct{ Value int }

func (directReplyResult) Name() string { return "direct_reply_result" }

type directReplySystem struct {
	cmds    Command[directReplyCmd]
	results Event[directReplyResult]
}

func (s *directReplySystem) Run(_ *World) {
	for cmd := range s.cmds.All() {
		p := cmd.Payload

		switch {
		case p.Skip:
			continue
		case p.UseSendTo:
			s.results.SendTo(cmd.PlayerID(), directReplyResult{Value: p.Value})
			continue
		case p.BroadcastFirst:
			s.results.Broadcast(directReplyResult{Value: -p.Value})
		}

		cmd.Reply(s.results, directReplyResult{Value: p.Value})

		if p.Twice {
			cmd.Reply(s.results, directReplyResult{Value: p.Value + 1000})
		}
	}
}

// directReplyFixture is a started World behind a real Connect server, so requests pass the same
// validation a client's do. published records every default event the tick dispatches.
type directReplyFixture struct {
	w         *World
	client    cardinalv1connect.CardinalServiceClient
	mu        sync.Mutex
	published []eventRecord
}

func newDirectReplyFixture(t *testing.T) *directReplyFixture {
	t.Helper()

	f := &directReplyFixture{w: newReplyTestWorld(t, func(w *World) {
		w.RegisterSystem(&directReplySystem{
			cmds:    w.RegisterCommand[directReplyCmd](),
			results: w.RegisterEvent[directReplyResult](),
		})
	})}

	publish := f.w.service.publishDefaultEvent
	f.w.events.registerHandler(eventKindDefault, func(ctx context.Context, evt eventRecord) error {
		f.mu.Lock()
		f.published = append(f.published, evt)
		f.mu.Unlock()

		return publish(ctx, evt)
	})

	mux, err := f.w.service.newMux(authenticatorDev{}.authenticate)
	require.NoError(t, err)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	f.client = cardinalv1connect.NewCardinalServiceClient(server.Client(), server.URL)

	return f
}

type directReplyOutcome struct {
	value int
	code  connect.Code
	err   error
}

// send starts a request as alice in the background and returns once its command is queued, or
// once the request failed before queueing.
func (f *directReplyFixture) send(t *testing.T, cmd directReplyCmd, eventName string) <-chan directReplyOutcome {
	t.Helper()

	data, err := serializeValue(cmd)
	require.NoError(t, err)

	queue := f.w.commands.queues[f.w.commands.catalog[cmd.Name()]]
	queued := queue.len()
	out := make(chan directReplyOutcome, 1)

	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), scwrReplyTimeout)
		defer cancel()

		req := connect.NewRequest(&cardinalv1.SendCommandWithReplyRequest{
			Command:   &iscv1.Command{Name: cmd.Name(), Address: f.w.address, Payload: data},
			EventName: eventName,
		})
		req.Header().Set(devPlayerIDHeader, "alice")

		resp, err := f.client.SendCommandWithReply(ctx, req)
		if err != nil {
			out <- directReplyOutcome{code: connect.CodeOf(err), err: err}
			return
		}

		var result directReplyResult

		err = deserializeValue(resp.Msg.GetEvent().GetPayload(), &result)
		out <- directReplyOutcome{value: result.Value, err: err}
	}()

	require.Eventually(t, func() bool { return queue.len() > queued || len(out) != 0 },
		time.Second, time.Millisecond, "the request neither queued its command nor failed")

	return out
}

func (f *directReplyFixture) tick() {
	f.w.Tick(time.Unix(int64(f.w.currentTick.height)+1, 0))
}

func (f *directReplyFixture) events() []eventRecord {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.published)
}

// receive returns the request's outcome, failing the test if it does not arrive in time.
func receive(t *testing.T, out <-chan directReplyOutcome) directReplyOutcome {
	t.Helper()

	select {
	case res := <-out:
		return res
	case <-time.After(scwrReplyTimeout):
		require.FailNow(t, "the request got no outcome")
		return directReplyOutcome{}
	}
}

// A request that omits event_name gets the reply to its own command. When the system skips its
// command, the request fails at the end of the tick instead of taking the reply to the player's
// next command or waiting out its deadline.
func TestService_SendCommandWithReply_ReplyAnswersItsOwnCommand(t *testing.T) {
	t.Parallel()

	f := newDirectReplyFixture(t)
	skipped := f.send(t, directReplyCmd{Value: 1, Skip: true}, "")
	answered := f.send(t, directReplyCmd{Value: 2}, "")
	f.tick()

	start := time.Now()
	res := receive(t, skipped)
	assert.Equal(t, connect.CodeFailedPrecondition, res.code, "error: %v", res.err)
	assert.Less(t, time.Since(start), scwrReplyTimeout/2, "the skipped request fails at the end of its tick")

	res = receive(t, answered)
	require.NoError(t, res.err)
	assert.Equal(t, 2, res.value, "the answered request gets its own reply")
}

// Two requests from one player both name the event, and the system replies only to the second
// command. The reply answers the second request; the first, older request does not take it.
func TestService_SendCommandWithReply_NamedReplyAnswersItsOwnCommand(t *testing.T) {
	t.Parallel()

	f := newDirectReplyFixture(t)
	name := directReplyResult{}.Name()
	skipped := f.send(t, directReplyCmd{Value: 1, Skip: true}, name)
	answered := f.send(t, directReplyCmd{Value: 2}, name)
	f.tick()

	res := receive(t, answered)
	require.NoError(t, res.err)
	assert.Equal(t, 2, res.value, "the second request gets its own reply")
	assert.Never(t, func() bool { return len(skipped) != 0 }, 50*time.Millisecond, time.Millisecond,
		"the skipped request took another command's reply")
}

// A same-name broadcast sent in the same tick before the Reply does not take the waiter of a
// request that named the event: the command's Reply answers it.
func TestService_SendCommandWithReply_ReplyIsNotTakenByBroadcast(t *testing.T) {
	t.Parallel()

	f := newDirectReplyFixture(t)
	out := f.send(t, directReplyCmd{Value: 5, BroadcastFirst: true}, directReplyResult{}.Name())
	f.tick()

	res := receive(t, out)
	require.NoError(t, res.err)
	assert.Equal(t, 5, res.value, "the reply, not the earlier broadcast, answers the request")
}

// Each combination of client (names event_name or omits it) and system (replies with SendTo or
// Reply) has one defined outcome.
func TestService_SendCommandWithReply_EventNameAndReplyMatrix(t *testing.T) {
	t.Parallel()

	name := directReplyResult{}.Name()
	cases := []struct {
		desc      string
		eventName string
		useSendTo bool
		wantCode  connect.Code // 0 means the request gets the reply
	}{
		{desc: "named, system uses SendTo", eventName: name, useSendTo: true},
		{desc: "named, system uses Reply", eventName: name},
		{desc: "unnamed, system uses Reply"},
		{desc: "unnamed, system uses SendTo", useSendTo: true, wantCode: connect.CodeFailedPrecondition},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			f := newDirectReplyFixture(t)
			out := f.send(t, directReplyCmd{Value: 3, UseSendTo: tc.useSendTo}, tc.eventName)
			f.tick()

			res := receive(t, out)
			if tc.wantCode != 0 {
				assert.Equal(t, tc.wantCode, res.code, "error: %v", res.err)
				return
			}

			require.NoError(t, res.err)
			assert.Equal(t, 3, res.value)
		})
	}
}

// The first Reply answers the request. A second Reply still reaches the player's event stream but
// cannot answer the request again.
func TestService_SendCommandWithReply_FirstReplyAnswers(t *testing.T) {
	t.Parallel()

	f := newDirectReplyFixture(t)
	out := f.send(t, directReplyCmd{Value: 4, Twice: true}, "")
	f.tick()

	res := receive(t, out)
	require.NoError(t, res.err)
	assert.Equal(t, 4, res.value)

	var values []int

	for _, evt := range f.events() {
		if evt.payload.name == (directReplyResult{}).Name() {
			assert.Equal(t, PlayerID("alice"), evt.recipient, "a reply goes only to the sender")

			var r directReplyResult
			require.NoError(t, deserializeValue(evt.payload.data, &r))
			values = append(values, r.Value)
		}
	}

	assert.Equal(t, []int{4, 1004}, values, "both replies reach the player's stream")
}

// A command another shard sent has no player to answer: Reply sends nothing, and in particular
// does not broadcast the reply to every player.
func TestCommandContext_ReplyToShardCommandSendsNothing(t *testing.T) {
	t.Parallel()

	f := newDirectReplyFixture(t)
	data, err := serializeValue(directReplyCmd{Value: 6})
	require.NoError(t, err)

	from := RandServiceAddress(testutils.NewRand(t))
	require.NoError(t, f.w.commands.enqueue(t.Context(),
		&iscv1.Command{Name: directReplyCmd{}.Name(), Address: f.w.address, Payload: data}, shardSender(from)))

	require.NotPanics(t, f.tick)
	assert.Empty(t, f.events(), "a reply to a shard's command reaches no player")
}
