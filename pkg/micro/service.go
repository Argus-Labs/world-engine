package micro

import (
	"errors"

	"github.com/argus-labs/world-engine/pkg/telemetry"
	microv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/micro/v1"
	"github.com/nats-io/nats.go"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var ErrEndpointAlreadyExists = eris.New("endpoint already exists")

const pingEndpoint = "ping"

// Service represents a micro service that serves NATS endpoints and inter-shard commands.
type Service struct {
	tel       *telemetry.Telemetry
	client    *Client
	endpoints map[string]*nats.Subscription

	Address *ServiceAddress // This service's address
}

// NewService creates a new service with the given NATS client, service address, and telemetry.
func NewService(client *Client, address *ServiceAddress, tel *telemetry.Telemetry) *Service {
	return &Service{
		tel:       tel,
		client:    client,
		endpoints: make(map[string]*nats.Subscription),
		Address:   address,
	}
}

// Logger returns a logger for the service with service-specific context.
func (s *Service) Logger() *zerolog.Logger {
	logger := s.tel.GetLogger("service").With().
		Str("project", s.Address.GetProject()).
		Str("service_id", s.Address.GetServiceId()).
		Logger()

	return &logger
}

// AddPing registers the "<address>.ping" health endpoint, responding with an OK microv1.Response
// containing this service's address and echoing any non-empty request_id from the request.
func (s *Service) AddPing() error {
	if _, ok := s.endpoints[pingEndpoint]; ok {
		return eris.Wrap(ErrEndpointAlreadyExists, pingEndpoint)
	}

	sub, err := s.client.Subscribe(Endpoint(s.Address, pingEndpoint), func(msg *nats.Msg) {
		defer s.tel.RecoverAndFlush(true)

		log := s.tel.GetLogger("service.handler").With().Str("endpoint", pingEndpoint).Logger()

		// The response could otherwise arrive as a command on another service's subject; see command.go.
		if replyOutsideInbox(msg) {
			log.Error().Str("reply", msg.Reply).Msg("ping dropped: reply subject outside the inbox namespace")
			return
		}

		if msg.Reply == "" {
			return
		}

		resp := &microv1.Response{
			ServiceAddress: s.Address,
			Status:         status.New(codes.OK, "").Proto(),
		}

		if len(msg.Data) > 0 {
			var req microv1.Request
			if err := proto.Unmarshal(msg.Data, &req); err != nil {
				log.Error().Err(err).Msg("failed to unmarshal ping request")

				resp.Status = status.New(codes.Internal, "failed to unmarshal request").Proto()
			} else if req.GetRequestId() != "" {
				reqID := req.GetRequestId()
				resp.RequestId = &reqID
			}
		}

		data, err := proto.Marshal(resp)
		if err != nil {
			log.Error().Err(err).Msg("failed to marshal ping response")
			return
		}

		if err := msg.Respond(data); err != nil {
			log.Error().Err(err).Msg("failed to send ping response over NATS")
		}
	})
	if err != nil {
		return eris.Wrap(err, "failed to subscribe to ping endpoint")
	}

	s.endpoints[pingEndpoint] = sub

	return nil
}

// Close closes all the endpoints registered with the service.
func (s *Service) Close() error {
	var errs []error

	for _, sub := range s.endpoints {
		if err := sub.Unsubscribe(); err != nil {
			if !eris.Is(err, nats.ErrConnectionClosed) {
				s.Logger().Error().Err(err).Msg("failed to unsubscribe endpoint")
				errs = append(errs, err)
			}
		}
	}

	return errors.Join(errs...)
}
