package cardinal

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/testhook"

	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/argus-labs/world-engine/pkg/testutils"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// newRecordingTracer installs an in-memory span exporter as the global tracer provider for the
// test and returns it. Tests that call it must not run in parallel.
func newRecordingTracer(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()

	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, provider.Shutdown(context.Background()))
	})

	return exporter
}

func spansByName(exporter *tracetest.InMemoryExporter) map[string]tracetest.SpanStub {
	byName := map[string]tracetest.SpanStub{}
	for _, s := range exporter.GetSpans() {
		byName[s.Name] = s
	}

	return byName
}

type tracedSystem struct {
	runs int
}

func (s *tracedSystem) Run(*World) { s.runs++ }

// TestTickEmitsSpans checks the span tree a tracing backend receives for one tick: a root tick span
// with one child per system, the event dispatch, and the snapshot write.
func TestTickEmitsSpans(t *testing.T) {
	t.Setenv("LOG_LEVEL", "disabled")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	off := false
	w, err := NewWorld(WorldOptions{
		Project:             "trace",
		ShardID:             "0",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        1,
		Debug:               &off,
	})
	require.NoError(t, err)

	exporter := newRecordingTracer(t)

	sys := &tracedSystem{}
	w.RegisterSystem(sys, WithPhase(PostUpdate))
	w.init()
	exporter.Reset()

	w.Tick(time.Now())
	require.Equal(t, 1, sys.runs)

	require.Len(t, exporter.GetSpans(), 4, "tick, system, event dispatch, persist state")
	byName := spansByName(exporter)

	tick := byName[spanTick]
	require.False(t, tick.Parent.IsValid(), "tick is a root span")
	require.Contains(t, tick.Attributes, attrTickHeight.Int64(0))
	require.Contains(t, tick.Attributes, attrTickCommands.Int(0))

	const systemSpan = "*cardinal.tracedSystem"
	for _, name := range []string{systemSpan, spanEventDispatch, spanPersistState} {
		child, ok := byName[name]
		require.True(t, ok, "missing span %s", name)
		require.Equal(t, tick.SpanContext.SpanID(), child.Parent.SpanID(), "%s is a child of the tick", name)
	}

	require.Contains(t, byName[systemSpan].Attributes, attrSystemName.String(systemSpan))
	require.Contains(t, byName[systemSpan].Attributes, attrSystemHook.String("SYSTEM_HOOK_POST_UPDATE"))
	require.Contains(t, byName[spanPersistState].Attributes, attrSnapshotDue.Bool(true))
}

// gameSpanSystem stands in for game code that traces its own work and logs from inside a system.
type gameSpanSystem struct{}

func (gameSpanSystem) Run(w *World) {
	_, span := otel.Tracer("game").Start(w.Context(), "game.pathfind")
	span.End()
	w.Logger().Warn().Msg("pathfind done")
}

// TestSystemContextNestsGameSpansAndLogs checks that a span started from World.Context nests under
// the running system's span, that the system's log line carries that span's IDs, and that the next
// system's span is a sibling under the tick rather than a child of the previous system.
func TestSystemContextNestsGameSpansAndLogs(t *testing.T) {
	t.Setenv("LOG_LEVEL", "disabled")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	off := false
	w, err := NewWorld(WorldOptions{
		Project:             "trace",
		ShardID:             "0",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        1000,
		Debug:               &off,
	})
	require.NoError(t, err)

	var logs bytes.Buffer

	w.tel.Logger = zerolog.New(&logs)
	exporter := newRecordingTracer(t)

	w.RegisterSystem(&gameSpanSystem{})
	w.RegisterSystem(&tracedSystem{})
	w.init()
	exporter.Reset()

	w.Tick(time.Now())

	byName := spansByName(exporter)

	tick, gameSystem, game := byName[spanTick], byName["*cardinal.gameSpanSystem"], byName["game.pathfind"]
	for _, name := range []string{"*cardinal.gameSpanSystem", "*cardinal.tracedSystem"} {
		require.Equal(t, tick.SpanContext.SpanID(), byName[name].Parent.SpanID(), "%s is a child of the tick", name)
	}

	require.Equal(t, gameSystem.SpanContext.SpanID(), game.Parent.SpanID(), "game span nests under its system")
	require.Equal(t, tick.SpanContext.TraceID(), game.SpanContext.TraceID())

	var entry struct {
		TraceID string `json:"trace_id"`
		SpanID  string `json:"span_id"`
	}
	require.NoError(t, json.Unmarshal(logs.Bytes(), &entry))
	require.Equal(t, gameSystem.SpanContext.TraceID().String(), entry.TraceID)
	require.Equal(t, gameSystem.SpanContext.SpanID().String(), entry.SpanID)
	require.Equal(t, context.Background(), w.Context(), "no trace context leaks past the tick")
}

// TestRunSystemNestsGameSpansUnderSystemSpan checks that a system driven by cardinaltest's RunSystem sees
// the same span layout as a registered one, so tests of a game's own spans observe production nesting.
func TestRunSystemNestsGameSpansUnderSystemSpan(t *testing.T) {
	var rec testhook.Recorder

	w, err := newHarnessTestWorld(zerolog.NewTestWriter(t), func(*World) {}, &rec)
	require.NoError(t, err)

	exporter := newRecordingTracer(t)

	harnessRunSystem(w, &rec, &gameSpanSystem{})

	byName := spansByName(exporter)
	system, game := byName["*cardinal.gameSpanSystem"], byName["game.pathfind"]
	require.Contains(t, system.Attributes, attrSystemName.String("*cardinal.gameSpanSystem"))
	require.Equal(t, byName[spanTick].SpanContext.SpanID(), system.Parent.SpanID())
	require.Equal(t, system.SpanContext.SpanID(), game.Parent.SpanID(), "game span nests under the system span")
}

// TestTickLinksCommandsAndTracesEvents checks that a command enqueued under a request span shows up
// as a link on the tick that drains it, and that each published event gets its own span under the
// dispatch span.
func TestTickLinksCommandsAndTracesEvents(t *testing.T) {
	t.Setenv("LOG_LEVEL", "disabled")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	off := false
	w, err := NewWorld(WorldOptions{
		Project:             "trace",
		ShardID:             "1",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        1000,
		Debug:               &off,
	})
	require.NoError(t, err)
	exporter := newRecordingTracer(t)

	w.RegisterCommand[testutils.SimpleCommand]()
	w.init()

	// Enqueue a command the way the ConnectRPC handler does: under the request's span.
	requestCtx, requestSpan := otel.Tracer("test").Start(context.Background(), "request")
	require.NoError(t, w.commands.enqueue(requestCtx, &iscv1.Command{
		Name:    testutils.SimpleCommand{}.Name(),
		Address: w.address,
		Payload: testutils.SimpleCommand{Value: 7}.MarshalWire(),
	}, playerSender("player-1")))
	requestSpan.End()

	w.events.enqueue(
		eventRecord{
			kind:      eventKindDefault,
			payload:   encodeTestEvent(t, testutils.SimpleEvent{Value: 1}),
			recipient: "player-1",
		},
	)
	exporter.Reset()

	w.Tick(time.Now())

	byName := spansByName(exporter)
	tick := byName[spanTick]
	require.Contains(t, tick.Attributes, attrTickCommands.Int(1))
	require.Len(t, tick.Links, 1)
	require.Equal(t, requestSpan.SpanContext().SpanID(), tick.Links[0].SpanContext.SpanID())
	require.Contains(t, tick.Links[0].Attributes, attrCommandName.String(testutils.SimpleCommand{}.Name()))
	require.Contains(t, tick.Links[0].Attributes, attrCommandSender.String("player-1"))

	publish, ok := byName[spanEventPublish]
	require.True(t, ok, "missing event publish span")
	require.Equal(t, byName[spanEventDispatch].SpanContext.SpanID(), publish.Parent.SpanID())
	require.Contains(t, publish.Attributes, attrEventName.String(testutils.SimpleEvent{}.Name()))
	require.Contains(t, publish.Attributes, attrEventRecipient.String("player-1"))
	require.Contains(t, publish.Attributes, attrEventSubscribers.Int(0))
}

// TestTickSkipsLinksToUnsampledRequests checks that a command enqueued under a request span the
// sampler dropped adds no link to the tick: that request span was never exported, so the link
// would point at nothing. The command itself is still drained and counted.
func TestTickSkipsLinksToUnsampledRequests(t *testing.T) {
	t.Setenv("LOG_LEVEL", "disabled")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	off := false
	w, err := NewWorld(WorldOptions{
		Project:             "trace",
		ShardID:             "3",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        1000,
		Debug:               &off,
	})
	require.NoError(t, err)
	exporter := newRecordingTracer(t)

	w.RegisterCommand[testutils.SimpleCommand]()
	w.init()

	// A request span from a provider that samples nothing: a valid span context with the sampled
	// flag clear, which is what the ratio sampler hands a dropped SendCommand request.
	dropped := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))
	requestCtx, requestSpan := dropped.Tracer("test").Start(context.Background(), "request")
	require.True(t, requestSpan.SpanContext().IsValid())
	require.False(t, requestSpan.SpanContext().IsSampled())
	require.NoError(t, w.commands.enqueue(requestCtx, &iscv1.Command{
		Name:    testutils.SimpleCommand{}.Name(),
		Address: w.address,
		Payload: testutils.SimpleCommand{Value: 7}.MarshalWire(),
	}, playerSender("player-1")))
	requestSpan.End()
	exporter.Reset()

	w.Tick(time.Now())

	tick := spansByName(exporter)[spanTick]
	require.Contains(t, tick.Attributes, attrTickCommands.Int(1))
	require.Empty(t, tick.Links)
}

// TestInterShardCommandPropagatesTrace sends a command from shard A to shard B over NATS and checks
// that the command B drains carries A's trace, so B's tick links back into A's trace.
func TestInterShardCommandPropagatesTrace(t *testing.T) {
	// telemetry.New installs this in production; service fixtures skip it.
	previousPropagator := otel.GetTextMapPropagator()

	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(previousPropagator) })
	prng := testutils.NewRand(t)

	fixtureA := newServiceFixture(t, prng, true)
	fixtureB := newServiceFixture(t, prng, true)
	exporter := newRecordingTracer(t)

	payload := testutils.SimpleCommand{Value: prng.IntN(1_000_000)}
	require.NoError(t, fixtureA.svc.publishInterShardCommand(context.Background(), eventRecord{
		kind: eventKindInterShardCommand,
		payload: encodedEventPayload{
			name:    payload.Name(),
			address: fixtureB.world.address,
			data:    payload.MarshalWire(),
		},
	}))
	fixtureA.svc.drainInterShardCommands() // what the tick does after dispatch

	cmds := awaitCommands(t, fixtureB)

	var send tracetest.SpanStub

	require.Eventually(t, func() bool {
		var ok bool

		send, ok = spansByName(exporter)[spanInterShardSend]

		return ok
	}, 5*time.Second, 10*time.Millisecond, "missing inter-shard send span")
	require.Contains(t, send.Attributes, attrCommandTarget.String(micro.String(fixtureB.world.address)))

	require.True(t, cmds[0].span.IsValid(), "command lost its trace context crossing NATS")
	require.Equal(t, send.SpanContext.TraceID(), cmds[0].span.TraceID())
}

// TestTickCapsCommandLinks checks that the tick span links the first sampled commands up to the
// tracer provider's link limit and reports every drained command in its attributes. The cap tracks
// OTEL_SPAN_LINK_COUNT_LIMIT below and above the SDK default (128), so cardinal never builds a link
// only for the SDK to drop it: before the fix the cap was a hardcoded 128.
func TestTickCapsCommandLinks(t *testing.T) {
	for _, tc := range []struct {
		name        string
		envLimit    string // OTEL_SPAN_LINK_COUNT_LIMIT; empty leaves it unset.
		wantCap     int
		numCommands int
	}{
		{name: "default limit", wantCap: 128, numCommands: 128 + 5},
		{name: "env limit below default", envLimit: "64", wantCap: 64, numCommands: 200},
		{name: "env limit above default", envLimit: "256", wantCap: 256, numCommands: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envLimit != "" {
				t.Setenv("OTEL_SPAN_LINK_COUNT_LIMIT", tc.envLimit)
			}

			t.Setenv("LOG_LEVEL", "disabled")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

			off := false
			w, err := NewWorld(WorldOptions{
				Project:             "trace",
				ShardID:             "link-cap",
				TickRate:            60,
				SnapshotStorageType: snapshot.StorageTypeNop,
				SnapshotRate:        1000,
				Debug:               &off,
			})
			require.NoError(t, err)
			require.Equal(t, tc.wantCap, w.tel.MaxCommandLinks(), "cap must track the provider's link limit")

			exporter := newRecordingTracer(t)

			w.RegisterCommand[testutils.SimpleCommand]()
			w.init()
			scs := enqueueDistinctSampledCommands(t, w, tc.numCommands)

			exporter.Reset()

			w.Tick(time.Now())

			tick := spansByName(exporter)[spanTick]
			wantLinks := min(tc.wantCap, tc.numCommands)
			require.Contains(t, tick.Attributes, attrTickCommands.Int(tc.numCommands))
			require.Len(t, tick.Links, wantLinks)
			require.Zero(t, tick.DroppedLinks, "links past the cap must not be built and then dropped by the SDK")

			// The cap keeps the prefix: commands within it are linked, commands past it are not.
			kept := keptLinkSpanIDs(t, tick)
			for i, sc := range scs {
				_, ok := kept[sc.SpanID()]
				require.Equal(t, i < wantLinks, ok, "command #%d linked", i)
			}
		})
	}
}

// enqueueDistinctSampledCommands enqueues n commands under n distinct, sampled request spans,
// mirroring the production ConnectRPC handler which traces each inbound command request
// independently (one server span per request). It returns the request spans' SpanContexts in
// enqueue order so tests can assert which commands the tick span links to. The recording tracer
// must already be installed so the spans carry sampled SpanContexts.
func enqueueDistinctSampledCommands(t *testing.T, w *World, n int) []oteltrace.SpanContext {
	t.Helper()

	tr := otel.Tracer("test")

	scs := make([]oteltrace.SpanContext, n)
	for i := range n {
		ctx, span := tr.Start(context.Background(), "request")
		scs[i] = span.SpanContext()
		require.True(t, scs[i].IsSampled(), "request span must be sampled so it produces a link")
		require.NoError(t, w.commands.enqueue(ctx, &iscv1.Command{
			Name:    testutils.SimpleCommand{}.Name(),
			Address: w.address,
			Payload: testutils.SimpleCommand{Value: i}.MarshalWire(),
		}, playerSender("player-1")))
		span.End()
	}

	return scs
}

// keptLinkSpanIDs returns the set of SpanIDs the tick span linked to.
func keptLinkSpanIDs(t *testing.T, span tracetest.SpanStub) map[oteltrace.SpanID]struct{} {
	t.Helper()

	ids := make(map[oteltrace.SpanID]struct{}, len(span.Links))
	for _, l := range span.Links {
		ids[l.SpanContext.SpanID()] = struct{}{}
	}

	return ids
}
