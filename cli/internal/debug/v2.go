package debug

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"connectrpc.com/connect"

	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"
	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"

	"github.com/argus-labs/world-engine/cli/internal/shardclient"
)

// Protocol names the debug service a shard speaks: the first Cardinal's (v1), or the one of a
// shard built on the new runtime (v2).
type Protocol string

const (
	// ProtocolAuto asks the shard: v2 when it describes itself as such a shard, else v1.
	ProtocolAuto Protocol = "auto"
	ProtocolV1   Protocol = "v1"
	ProtocolV2   Protocol = "v2"
)

// resetTicks is how many ticks a reset takes on a v2 shard: the tick that takes the request
// wipes the run, and the next runs the Init systems.
const resetTicks = 2

// ParseProtocol reads a protocol as a flag or a tool's input gives it. Empty means auto.
func ParseProtocol(s string) (Protocol, error) {
	switch p := Protocol(strings.ToLower(strings.TrimSpace(s))); p {
	case "":
		return ProtocolAuto, nil
	case ProtocolAuto, ProtocolV1, ProtocolV2:
		return p, nil
	default:
		return "", fmt.Errorf("protocol must be one of auto, v1, v2; got %q", s)
	}
}

// Dial returns a client of a shard's debug service, on which the actions of this package run
// whichever runtime the shard is built on. at is where the service is: the management listener
// of a shard on the new runtime, with its token, or the API of a shard of the first Cardinal,
// whose service is sent no token. With ProtocolAuto the shard is asked once, when the client is
// first used, and that question, sent before the answer is known, carries the token: nothing is
// sent before it.
func Dial(at shardclient.Management, protocol Protocol) cardinalv1connect.DebugServiceClient {
	switch protocol {
	case ProtocolV1:
		return NewClient(at.URL)
	case ProtocolV2:
		return NewV2Client(at.Debug())
	case ProtocolAuto:
		return &autoClient{at: at}
	default:
		return &autoClient{at: at}
	}
}

// DialInstance returns a client of the debug service of a shard instance that `world start`
// runs, whichever runtime it is built on. at is the instance's management listener with its
// token, which a shard on the new runtime serves its debug service on; its URL is empty when the
// instance's container publishes none. api is the instance's address through the edge, which a
// shard of the first Cardinal serves its debug service on. With ProtocolAuto the management
// listener is asked first, and a shard that does not answer there as a shard on the new runtime
// is spoken to at api as the first Cardinal's.
func DialInstance(at shardclient.Management, api string, protocol Protocol) cardinalv1connect.DebugServiceClient {
	switch protocol {
	case ProtocolV1:
		return NewClient(api)
	case ProtocolV2:
		return NewV2Client(at.Debug())
	case ProtocolAuto:
		return &autoClient{at: at, v1: api}
	default:
		return &autoClient{at: at, v1: api}
	}
}

// manyStepper is a client whose shard steps several ticks in one request.
type manyStepper interface {
	StepTicks(ctx context.Context, ticks uint32) (uint64, error)
}

// stepN steps a paused shard a number of ticks and returns the tick it then stands at: in one
// request when the shard's service takes a count, which a v2 shard's does, and else one tick at
// a time. The error is the service's own, with its code.
func stepN(ctx context.Context, client cardinalv1connect.DebugServiceClient, ticks uint32) (uint64, error) {
	if many, ok := client.(manyStepper); ok {
		return many.StepTicks(ctx, ticks)
	}

	var tick uint64

	for range max(ticks, 1) {
		res, err := client.Step(ctx, connect.NewRequest(&cardinalv1.StepRequest{}))
		if err != nil {
			return tick, err
		}

		tick = res.Msg.GetTickHeight()
	}

	return tick, nil
}

// -------------------------------------------------------------------------------------------------
// A v2 shard behind the v1 client
// -------------------------------------------------------------------------------------------------

// v2Client speaks to a v2 shard's debug service and answers as the v1 service does, so that the
// actions, written against v1, drive either. The v2 service keeps v1's names, its tick heights
// and its "failed precondition" for a step on a running shard, so most methods only translate.
type v2Client struct {
	v2 worldv2connect.DebugServiceClient
}

// NewV2Client returns a v1 debug client that drives a v2 shard. Its Introspect and GetState
// answer "unimplemented": a v2 shard's description and state have shapes of their own, which
// package shardclient reads.
func NewV2Client(v2 worldv2connect.DebugServiceClient) cardinalv1connect.DebugServiceClient {
	return &v2Client{v2: v2}
}

func (c *v2Client) Pause(
	ctx context.Context, _ *connect.Request[cardinalv1.PauseRequest],
) (*connect.Response[cardinalv1.PauseResponse], error) {
	res, err := c.v2.Pause(ctx, connect.NewRequest(&worldv2.PauseRequest{}))
	if err != nil {
		return nil, err
	}

	return connect.NewResponse(&cardinalv1.PauseResponse{TickHeight: res.Msg.GetTickHeight()}), nil
}

func (c *v2Client) Resume(
	ctx context.Context, _ *connect.Request[cardinalv1.ResumeRequest],
) (*connect.Response[cardinalv1.ResumeResponse], error) {
	if _, err := c.v2.Resume(ctx, connect.NewRequest(&worldv2.ResumeRequest{})); err != nil {
		return nil, err
	}

	return connect.NewResponse(&cardinalv1.ResumeResponse{}), nil
}

func (c *v2Client) Step(
	ctx context.Context, _ *connect.Request[cardinalv1.StepRequest],
) (*connect.Response[cardinalv1.StepResponse], error) {
	tick, err := c.StepTicks(ctx, 1)
	if err != nil {
		return nil, err
	}

	return connect.NewResponse(&cardinalv1.StepResponse{TickHeight: tick}), nil
}

// StepTicks steps the shard a number of ticks in one request.
func (c *v2Client) StepTicks(ctx context.Context, ticks uint32) (uint64, error) {
	res, err := c.v2.Step(ctx, connect.NewRequest(&worldv2.StepRequest{Ticks: ticks}))
	if err != nil {
		return 0, err
	}

	return res.Msg.GetTickHeight(), nil
}

// Reset resets a paused shard and leaves it paused on its initial state, as the v1 service does.
//
// A v2 shard takes a reset as an input of its next tick, whether it is paused or not: that tick
// wipes the run and the one after it runs the Init systems. So the shard must be paused, as v1
// demands, and is stepped through both ticks. The game's manifest must include the host's debug
// module; without it the shard answers "unimplemented".
func (c *v2Client) Reset(
	ctx context.Context, _ *connect.Request[cardinalv1.ResetRequest],
) (*connect.Response[cardinalv1.ResetResponse], error) {
	_, paused, err := shardclient.DebugStatus(ctx, c.v2)
	if err != nil {
		return nil, err
	}

	if !paused {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the shard is not paused"))
	}

	if _, err := c.v2.Reset(ctx, connect.NewRequest(&worldv2.ResetRequest{})); err != nil {
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf(
				"a reset needs server.DebugModule() among the game's modules, and an entry for it in "+
					"world.lock (world gen): %w", err))
		}

		return nil, err
	}

	if _, err := c.StepTicks(ctx, resetTicks); err != nil {
		return nil, connect.NewError(connect.CodeOf(err),
			fmt.Errorf("the reset was requested, but the ticks that carry it out did not run: %w", err))
	}

	return connect.NewResponse(&cardinalv1.ResetResponse{}), nil
}

func (c *v2Client) Introspect(
	context.Context, *connect.Request[cardinalv1.IntrospectRequest],
) (*connect.Response[cardinalv1.IntrospectResponse], error) {
	return nil, errNotV1("description")
}

func (c *v2Client) GetState(
	context.Context, *connect.Request[cardinalv1.GetStateRequest],
) (*connect.Response[cardinalv1.GetStateResponse], error) {
	return nil, errNotV1("state")
}

func errNotV1(what string) error {
	return connect.NewError(connect.CodeUnimplemented,
		fmt.Errorf("the shard is built on the new runtime: its %s has no v1 form", what))
}

// -------------------------------------------------------------------------------------------------
// Asking the shard
// -------------------------------------------------------------------------------------------------

// autoClient is a debug client that finds out on its first definitive answer which service its
// shard speaks, by asking it to describe itself as a v2 shard does. A shard that describes itself
// is driven as v2, and so is a management listener that wants the operator's token; an address
// that definitively answers not-served is cached as v1. Transient failures (connection refused,
// timeouts, cancellation) are not cached so a subsequent call re-probes once the shard is up.
type autoClient struct {
	at shardclient.Management
	// v1 is where the first Cardinal's service is asked when the shard does not answer at at as a
	// shard on the new runtime: an instance's address through the edge (DialInstance). Empty means
	// at.URL.
	v1 string

	mu       sync.Mutex
	resolved bool
	// probing is non-nil while an Introspect probe is in flight; closed when the probe finishes
	// so concurrent callers coalesce without holding mu across the network RPC and still honor
	// their own context cancellation.
	probing chan struct{}
	client  cardinalv1connect.DebugServiceClient
	// notV2 is set when the address answered, and said that it does not serve the v2 service.
	notV2 bool
	// v2Err is why the management listener of an instance did not take the v2 service.
	v2Err error
}

type resolvedClient struct {
	client cardinalv1connect.DebugServiceClient
	notV2  bool
	v2Err  error
}

func (a *autoClient) fallbackClient() cardinalv1connect.DebugServiceClient {
	if a.v1 != "" {
		return NewClient(a.v1)
	}

	return NewClient(a.at.URL)
}

func (a *autoClient) resolve(ctx context.Context) resolvedClient {
	for {
		a.mu.Lock()
		if a.resolved {
			res := resolvedClient{client: a.client, notV2: a.notV2, v2Err: a.v2Err}
			a.mu.Unlock()

			return res
		}

		if a.at.URL == "" {
			// An instance whose container publishes no management listener.
			a.client = NewClient(a.v1)
			a.resolved = true
			res := resolvedClient{client: a.client}
			a.mu.Unlock()

			return res
		}

		if wait := a.probing; wait != nil {
			a.mu.Unlock()

			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return resolvedClient{client: a.fallbackClient(), v2Err: ctx.Err()}
			}
		}

		done := make(chan struct{})
		a.probing = done
		a.mu.Unlock()

		return a.probe(ctx, done)
	}
}

func (a *autoClient) probe(ctx context.Context, done chan struct{}) resolvedClient {
	committed := false

	defer func() {
		if !committed {
			a.mu.Lock()
			a.probing = nil
			a.mu.Unlock()

			close(done)
		}
	}()

	v2 := a.at.Debug()
	_, err := v2.Introspect(ctx, connect.NewRequest(&worldv2.IntrospectRequest{}))

	a.mu.Lock()
	defer func() {
		a.probing = nil
		committed = true
		a.mu.Unlock()

		close(done)
	}()

	if err == nil || connect.CodeOf(err) == connect.CodeUnauthenticated {
		// A first Cardinal's API asks for no token: this is a management listener, and every
		// request says which token it wants.
		a.client = NewV2Client(v2)
		a.resolved = true

		return resolvedClient{client: a.client}
	}

	fallback := a.fallbackClient()
	notV2 := shardclient.NotServed(err)

	if notV2 {
		a.client, a.notV2, a.v2Err = fallback, true, err
		a.resolved = true
	}

	return resolvedClient{client: fallback, notV2: notV2, v2Err: err}
}

// explain adds, to the error of a shard that serves neither debug service, the likeliest cause.
func (a *autoClient) explain(err error, r resolvedClient) error {
	if err == nil || !shardclient.NotServed(err) {
		return err
	}

	if a.v1 != "" {
		if a.at.URL != "" && r.v2Err == nil {
			// The management listener took the v2 service: the error is the service's own.
			return err
		}

		// An instance of a world that its edge address answered for, as the first Cardinal's.
		if a.at.URL == "" {
			return connect.NewError(connect.CodeOf(err), fmt.Errorf(
				"%s serves no debug service, and its container publishes no management listener, which a shard "+
					"on the new runtime serves it on: start the world again with this CLI: %w", a.v1, err))
		}

		return connect.NewError(connect.CodeOf(err), fmt.Errorf(
			"the shard serves no debug service: its management listener at %s did not take it (%v), "+
				"and %s does not serve the first Cardinal's. A shard on the new runtime serves it only with "+
				"WORLD_DEBUG=true, which `world start` sets unless --no-debug: %w", a.at.URL, r.v2Err, a.v1, err))
	}

	if !r.notV2 {
		return err
	}

	return connect.NewError(connect.CodeOf(err), fmt.Errorf(
		"%s serves no debug service: a shard on the new runtime serves it on its management listener, "+
			"never on the address players reach, and only with WORLD_DEBUG=true; the shard logs the "+
			"listener as management_address (WORLD_MANAGEMENT_LISTEN, 127.0.0.1:5001 by default): %w",
		a.at.URL, err))
}

func (a *autoClient) Pause(
	ctx context.Context, req *connect.Request[cardinalv1.PauseRequest],
) (*connect.Response[cardinalv1.PauseResponse], error) {
	r := a.resolve(ctx)
	res, err := r.client.Pause(ctx, req)

	return res, a.explain(err, r)
}

func (a *autoClient) Resume(
	ctx context.Context, req *connect.Request[cardinalv1.ResumeRequest],
) (*connect.Response[cardinalv1.ResumeResponse], error) {
	r := a.resolve(ctx)
	res, err := r.client.Resume(ctx, req)

	return res, a.explain(err, r)
}

func (a *autoClient) Step(
	ctx context.Context, req *connect.Request[cardinalv1.StepRequest],
) (*connect.Response[cardinalv1.StepResponse], error) {
	r := a.resolve(ctx)
	res, err := r.client.Step(ctx, req)

	return res, a.explain(err, r)
}

// StepTicks steps the shard a number of ticks, in one request when its service takes a count.
func (a *autoClient) StepTicks(ctx context.Context, ticks uint32) (uint64, error) {
	r := a.resolve(ctx)
	tick, err := stepN(ctx, r.client, ticks)

	return tick, a.explain(err, r)
}

func (a *autoClient) Reset(
	ctx context.Context, req *connect.Request[cardinalv1.ResetRequest],
) (*connect.Response[cardinalv1.ResetResponse], error) {
	r := a.resolve(ctx)
	res, err := r.client.Reset(ctx, req)

	return res, a.explain(err, r)
}

func (a *autoClient) Introspect(
	ctx context.Context, req *connect.Request[cardinalv1.IntrospectRequest],
) (*connect.Response[cardinalv1.IntrospectResponse], error) {
	r := a.resolve(ctx)
	res, err := r.client.Introspect(ctx, req)

	return res, a.explain(err, r)
}

func (a *autoClient) GetState(
	ctx context.Context, req *connect.Request[cardinalv1.GetStateRequest],
) (*connect.Response[cardinalv1.GetStateResponse], error) {
	r := a.resolve(ctx)
	res, err := r.client.GetState(ctx, req)

	return res, a.explain(err, r)
}
