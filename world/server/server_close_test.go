package server_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
)

type resourceHostLink struct {
	listener             net.Listener
	recovered, closed    int
	recoverErr, closeErr error
}

func (l *resourceHostLink) Recovered(world.TickNum) error {
	l.recovered++
	return l.recoverErr
}
func (*resourceHostLink) Admit(dst []world.InputItem) []world.InputItem { return dst }
func (*resourceHostLink) Committed(*world.TickResult)                   {}
func (l *resourceHostLink) Close(ctx context.Context) error {
	l.closed++

	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 3*time.Second {
		return errors.New("HostLink.Close requires a live bounded context")
	}

	return errors.Join(l.listener.Close(), l.closeErr)
}

func newResourceHostLink(t *testing.T) *resourceHostLink {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	return &resourceHostLink{listener: ln}
}

func requireHostLinkReleased(t *testing.T, link *resourceHostLink) {
	t.Helper()
	require.Equal(t, 1, link.recovered)
	require.Equal(t, 1, link.closed)
	rebound, err := net.Listen("tcp", link.listener.Addr().String())
	require.NoError(t, err, "HostLink-owned listener must be released")
	require.NoError(t, rebound.Close())
}

func hostLinkOptions(link *resourceHostLink) []server.Option {
	return []server.Option{
		server.WithDevMode(true),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithHostLink(func(*srvGame) server.HostLink { return link }),
	}
}

func TestCloseUnservedHostLink(t *testing.T) {
	for _, failClose := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "close error"}[failClose], func(t *testing.T) {
			link := newResourceHostLink(t)
			if failClose {
				link.closeErr = errors.New("host close failed")
			}

			srv, err := server.New(world.MakeFactory(newSrvGame), hostLinkOptions(link)...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.Close() })
			require.ErrorIs(t, srv.Close(), link.closeErr)
			requireHostLinkReleased(t, link)
			require.NoError(t, srv.Close())
			require.Equal(t, 1, link.closed)
		})
	}
}

func TestNewBindFailureClosesHostLink(t *testing.T) {
	for _, admin := range []bool{false, true} {
		t.Run(map[bool]string{false: "public", true: "admin"}[admin], func(t *testing.T) {
			occupied, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)

			defer occupied.Close()

			link := newResourceHostLink(t)
			link.closeErr = errors.New("host close failed")

			opts := hostLinkOptions(link)
			if admin {
				opts = append(opts, server.WithAdminAddr(occupied.Addr().String()))
			} else {
				opts = append(opts, server.WithAddr(occupied.Addr().String()))
			}

			srv, err := server.New(world.MakeFactory(newSrvGame), opts...)
			require.Error(t, err)
			require.Nil(t, srv)

			var opErr *net.OpError
			require.ErrorAs(t, err, &opErr)
			require.ErrorIs(t, err, link.closeErr)
			requireHostLinkReleased(t, link)
		})
	}
}

type closeTrackingAuth struct {
	session.DevAuthenticator

	closed int
}

func (a *closeTrackingAuth) Close() { a.closed++ }

func TestNewRecoveryFailureClosesHostLink(t *testing.T) {
	link := newResourceHostLink(t)
	link.recoverErr = errors.New("recovery failed")
	link.closeErr = errors.New("host close failed")
	auth := &closeTrackingAuth{}
	opts := append(hostLinkOptions(link), server.WithAuth(auth))
	srv, err := server.New(world.MakeFactory(newSrvGame), opts...)
	require.ErrorIs(t, err, link.recoverErr)
	require.ErrorIs(t, err, link.closeErr)
	require.Nil(t, srv)
	requireHostLinkReleased(t, link)
	require.Equal(t, 1, auth.closed)
}

func TestServeShutdownClosesHostLinkOnce(t *testing.T) {
	link := newResourceHostLink(t)
	srv, err := server.New(world.MakeFactory(newSrvGame), hostLinkOptions(link)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	require.Eventually(t, func() bool {
		resp, reqErr := http.Get("http://" + srv.Addr() + "/readyz")
		if reqErr != nil {
			return false
		}
		defer resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 3*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	requireHostLinkReleased(t, link)
	require.NoError(t, srv.Close())
	require.Equal(t, 1, link.closed)
}
