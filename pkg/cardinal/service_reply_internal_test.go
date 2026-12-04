package cardinal

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http/httptest"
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
	w.RegisterSystem(&refusedReplySystem{
		cmds:      w.RegisterCommand[refusedReplyCmd](),
		shardCmds: w.RegisterCommand[refusedShardOnlyCmd](FromShards),
		results:   w.RegisterEvent[refusedReplyResult](),
	})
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
