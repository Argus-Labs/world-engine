package host

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// linkService is the v2 link service: an operator's view of what the shard's links wait on them
// for, and the means to resolve it. It is served on the management listener when a link in
// Options.Links is an OperableLink.
//
// Every call runs between two ticks, on the tick loop's goroutine, although the links' operations
// may be called from anywhere: so a call never reaches a link before it has recovered or after it
// has been closed, and a shard that is stopping answers it with CodeUnavailable.
type linkService struct {
	host  *Host
	links []OperableLink
}

var _ cardinalv2connect.LinkServiceHandler = (*linkService)(nil)

// Parked implements the link service.
func (s *linkService) Parked(
	ctx context.Context, _ *connect.Request[cardinalv2.ParkedRequest],
) (*connect.Response[cardinalv2.ParkedResponse], error) {
	var parked []ParkedDestination

	err := s.host.serveBetween(ctx, func() {
		for _, link := range s.links {
			parked = append(parked, link.Parked()...)
		}
	})
	if err != nil {
		return nil, err
	}

	// Each link lists its own in address order; together they are listed the same way.
	slices.SortStableFunc(parked, func(a, b ParkedDestination) int { return cmp.Compare(a.To, b.To) })

	resp := &cardinalv2.ParkedResponse{Destinations: make([]*cardinalv2.ParkedDestination, len(parked))}

	for i := range parked {
		p := &parked[i]
		resp.Destinations[i] = &cardinalv2.ParkedDestination{
			Address:          string(p.To),
			Reason:           p.Reason,
			Tick:             uint64(p.Refused.Tick),
			Seq:              p.Refused.Seq,
			ParkedAtUnixNano: p.Since.UnixNano(),
			Messages:         uint64(max(p.Messages, 0)),
			Bytes:            uint64(max(p.Bytes, 0)),
		}
	}

	return connect.NewResponse(resp), nil
}

// Retry implements the link service.
func (s *linkService) Retry(
	ctx context.Context, req *connect.Request[cardinalv2.RetryRequest],
) (*connect.Response[cardinalv2.RetryResponse], error) {
	if err := s.resolve(ctx, req.Msg.GetAddress(), "retried", OperableLink.Retry); err != nil {
		return nil, err
	}

	return connect.NewResponse(&cardinalv2.RetryResponse{}), nil
}

// Drop implements the link service.
func (s *linkService) Drop(
	ctx context.Context, req *connect.Request[cardinalv2.DropRequest],
) (*connect.Response[cardinalv2.DropResponse], error) {
	if err := s.resolve(ctx, req.Msg.GetAddress(), "dropped the refused message of", OperableLink.Drop); err != nil {
		return nil, err
	}

	return connect.NewResponse(&cardinalv2.DropResponse{}), nil
}

// errNotParked reports an address no link has parked.
var errNotParked = errors.New("host: no link has parked the destination")

// resolve runs an operator's action on every link that has parked the destination at address,
// and logs it. An address no link has parked is CodeNotFound.
func (s *linkService) resolve(
	ctx context.Context, address, did string, act func(OperableLink, cardinal.Address) error,
) error {
	to := cardinal.Address(address)

	var (
		acted int
		errs  []error
	)

	err := s.host.serveBetween(ctx, func() {
		for _, link := range s.links {
			if !slices.ContainsFunc(link.Parked(), func(p ParkedDestination) bool { return p.To == to }) {
				continue
			}

			if err := act(link, to); err != nil {
				errs = append(errs, err)

				continue
			}

			acted++
		}
	})

	switch {
	case err != nil:
		return err
	case len(errs) > 0:
		return connect.NewError(connect.CodeFailedPrecondition, errors.Join(errs...))
	case acted == 0:
		return connect.NewError(connect.CodeNotFound,
			fmt.Errorf("%w: %q (Parked lists the parked destinations)", errNotParked, address))
	}

	s.host.log.Warn().Str("to", address).Msg("an operator " + did + " a parked destination")

	return nil
}
