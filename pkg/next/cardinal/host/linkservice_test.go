package host_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// operable is a link that offers an operator its parked destinations, and records what the
// operator did. Its other calls do nothing.
type operable struct {
	mu      sync.Mutex
	parked  []host.ParkedDestination
	retried []cardinal.Address
	dropped []cardinal.Address
}

var _ host.OperableLink = (*operable)(nil)

func (*operable) Recovered(*cardinal.Shard, uint64, cardinal.TickNum) error { return nil }
func (*operable) Admit(dst []cardinal.Input) []cardinal.Input               { return dst }
func (*operable) Committed(*cardinal.TickResult, []cardinal.Reply)          {}
func (*operable) Durable(cardinal.TickNum)                                  {}
func (*operable) Close(context.Context) error                               { return nil }

func (o *operable) Parked() []host.ParkedDestination {
	o.mu.Lock()
	defer o.mu.Unlock()

	return slices.Clone(o.parked)
}

func (o *operable) Retry(to cardinal.Address) error {
	return o.resume(to, &o.retried)
}

func (o *operable) Drop(to cardinal.Address) error {
	return o.resume(to, &o.dropped)
}

func (o *operable) resume(to cardinal.Address, into *[]cardinal.Address) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	i := slices.IndexFunc(o.parked, func(p host.ParkedDestination) bool { return p.To == to })
	if i < 0 {
		return errors.New("not parked")
	}

	o.parked = slices.Delete(o.parked, i, i+1)

	*into = append(*into, to)

	return nil
}

// done returns the addresses the operator retried, and the ones it dropped.
func (o *operable) done() ([]cardinal.Address, []cardinal.Address) {
	o.mu.Lock()
	defer o.mu.Unlock()

	return slices.Clone(o.retried), slices.Clone(o.dropped)
}

// linkClient returns a client of a host's link service on its management listener, and the
// function that closes its connections.
func linkClient(r *running, opts ...connect.ClientOption) (cardinalv2connect.LinkServiceClient, func()) {
	httpClient, closeIdle := transport.NewH2CClient()

	return cardinalv2connect.NewLinkServiceClient(httpClient, "http://"+r.host.ManagementAddr().String(), opts...),
		closeIdle
}

// TestTheLinkServiceServesAnOperableLink: a host whose link is a host.OperableLink binds the
// management listener without Options.Debug and serves the link service on it, and only there:
// Parked lists what the links have parked, in address order, and Retry and Drop reach the link
// that parked the address and no other; an address nobody parked is not found. The debug service
// is not served without Options.Debug, and a host whose links offer nothing binds no management
// listener (review F12).
func TestTheLinkServiceServesAnOperableLink(t *testing.T) {
	t.Parallel()

	since := time.Date(2031, 2, 3, 4, 5, 6, 0, time.UTC)
	first := &operable{parked: []host.ParkedDestination{
		{
			To: "game.west", Refused: cardinal.OutboxID{Tick: 7, Seq: 2}, Reason: "maximum payload exceeded",
			Since: since, Messages: 3, Bytes: 300,
		},
		{To: "game.zeta", Refused: cardinal.OutboxID{Tick: 9}, Reason: "too large", Since: since},
	}}
	second := &operable{parked: []host.ParkedDestination{
		{To: "game.east", Refused: cardinal.OutboxID{Tick: 8}, Reason: "too large", Since: since},
	}}

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.Links = []host.Link{first, &recordingLink{}, second}

	r := serve(t, opts, mods)
	require.NotNil(t, r.host.ManagementAddr(), "an operable link needs the management listener")

	links, closeLinks := linkClient(r)
	defer closeLinks()

	ctx := t.Context()

	got, err := links.Parked(ctx, request(&cardinalv2.ParkedRequest{}))
	require.NoError(t, err)

	addresses := make([]string, 0, len(got.Msg.GetDestinations()))
	for _, d := range got.Msg.GetDestinations() {
		addresses = append(addresses, d.GetAddress())
	}

	assert.Equal(t, []string{"game.east", "game.west", "game.zeta"}, addresses)

	west := got.Msg.GetDestinations()[1]
	assert.Equal(t, "maximum payload exceeded", west.GetReason())
	assert.Equal(t, uint64(7), west.GetTick())
	assert.Equal(t, uint32(2), west.GetSeq())
	assert.Equal(t, since.UnixNano(), west.GetParkedAtUnixNano())
	assert.Equal(t, uint64(3), west.GetMessages())
	assert.Equal(t, uint64(300), west.GetBytes())

	// Each operation reaches the link that parked the address.
	_, err = links.Retry(ctx, request(&cardinalv2.RetryRequest{Address: "game.west"}))
	require.NoError(t, err)

	_, err = links.Drop(ctx, request(&cardinalv2.DropRequest{Address: "game.east"}))
	require.NoError(t, err)

	retried, dropped := first.done()
	assert.Equal(t, []cardinal.Address{"game.west"}, retried)
	assert.Empty(t, dropped)

	retried, dropped = second.done()
	assert.Empty(t, retried)
	assert.Equal(t, []cardinal.Address{"game.east"}, dropped)

	// An address no link has parked, any more or ever, is not found; an empty one is invalid.
	_, err = links.Retry(ctx, request(&cardinalv2.RetryRequest{Address: "game.west"}))
	requireCode(t, connect.CodeNotFound, err)

	_, err = links.Drop(ctx, request(&cardinalv2.DropRequest{Address: "game.nowhere"}))
	requireCode(t, connect.CodeNotFound, err)

	_, err = links.Retry(ctx, request(&cardinalv2.RetryRequest{}))
	requireCode(t, connect.CodeInvalidArgument, err)

	got, err = links.Parked(ctx, request(&cardinalv2.ParkedRequest{}))
	require.NoError(t, err)
	require.Len(t, got.Msg.GetDestinations(), 1)
	assert.Equal(t, "game.zeta", got.Msg.GetDestinations()[0].GetAddress())

	// Not on the session listener, and no debug service beside it without Options.Debug.
	httpClient, closeIdle := transport.NewH2CClient()
	defer closeIdle()

	_, err = cardinalv2connect.NewLinkServiceClient(httpClient, r.url).
		Parked(ctx, request(&cardinalv2.ParkedRequest{}))
	requireCode(t, connect.CodeUnimplemented, err)

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	_, err = debug.Pause(ctx, request(&cardinalv2.PauseRequest{}))
	requireCode(t, connect.CodeUnimplemented, err)

	// Links that offer nothing need no management listener.
	plain := options(t, t.TempDir(), mods)
	plain.Links = []host.Link{&recordingLink{}}

	assert.Nil(t, serve(t, plain, mods).host.ManagementAddr())
}

// TestTheLinkServiceNeedsTheToken: with an operator token, every call of the link service must
// carry it, before anything reaches a link; a host whose link service is all it manages still
// refuses an address off the loopback interface without a token (review F12, F17).
func TestTheLinkServiceNeedsTheToken(t *testing.T) {
	t.Parallel()

	const token = "a-long-random-operator-token"

	link := &operable{parked: []host.ParkedDestination{{To: "game.west", Reason: "too large"}}}

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.Links = []host.Link{link}
	opts.ManagementToken = token

	r := serve(t, opts, mods)

	anonymous, closeAnonymous := linkClient(r)
	defer closeAnonymous()

	ctx := t.Context()

	_, err := anonymous.Parked(ctx, request(&cardinalv2.ParkedRequest{}))
	requireCode(t, connect.CodeUnauthenticated, err)
	require.ErrorContains(t, err, "CARDINAL_MANAGEMENT_TOKEN")

	_, err = anonymous.Retry(ctx, request(&cardinalv2.RetryRequest{Address: "game.west"}))
	requireCode(t, connect.CodeUnauthenticated, err)

	_, err = anonymous.Drop(ctx, request(&cardinalv2.DropRequest{Address: "game.west"}))
	requireCode(t, connect.CodeUnauthenticated, err)

	retried, dropped := link.done()
	require.Empty(t, retried)
	require.Empty(t, dropped)

	operator, closeOperator := linkClient(r, connect.WithInterceptors(bearer(token)))
	defer closeOperator()

	_, err = operator.Retry(ctx, request(&cardinalv2.RetryRequest{Address: "game.west"}))
	require.NoError(t, err)

	retried, _ = link.done()
	assert.Equal(t, []cardinal.Address{"game.west"}, retried)

	// Off the loopback interface, a host with an operable link and no Debug needs a token too.
	public := options(t, t.TempDir(), mods)
	public.Links = []host.Link{&operable{}}
	public.ManagementListen = "0.0.0.0:0"

	_, err = host.New(public, mods...)
	require.ErrorContains(t, err, "CARDINAL_MANAGEMENT_TOKEN")
}

// TestTheLinkServiceAnswersUnavailableOnceTheShardStops: a call that reaches the link service
// after the tick loop has stopped reaches no link, which may be closed, and says the shard is
// unavailable.
func TestTheLinkServiceAnswersUnavailableOnceTheShardStops(t *testing.T) {
	t.Parallel()

	link := &operable{parked: []host.ParkedDestination{{To: "game.west", Reason: "too large"}}}

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.Links = []host.Link{link}

	h, err := host.New(opts, mods...)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- h.Serve(ctx) }()

	// The loop runs a request once it ticks.
	require.NoError(t, h.Between(t.Context(), func() {}))
	cancel()
	require.NoError(t, <-done)

	err = host.CallLinkService(h, func(s cardinalv2connect.LinkServiceHandler) error {
		_, err := s.Retry(t.Context(), request(&cardinalv2.RetryRequest{Address: "game.west"}))

		return err
	})
	requireCode(t, connect.CodeUnavailable, err)

	retried, _ := link.done()
	assert.Empty(t, retried)
}
