package session

import (
	"net/http"
	"time"
)

const (
	// readHeaderTimeout bounds how long a connection may take to send its request headers.
	readHeaderTimeout = 10 * time.Second
	// connectionProbe is how long an HTTP/2 connection may be silent before it is pinged, how
	// long the ping may go unanswered, and how long a write to it may make no progress, before
	// the connection is closed.
	connectionProbe = 15 * time.Second
)

// NewHTTPServer returns an HTTP server for handler that speaks HTTP/1.1 and unencrypted HTTP/2,
// which the session streams need.
//
// A connection whose peer is gone without saying so, a phone that left its network, is found by
// HTTP/2 pings and closed, which ends its sessions. The lag policy alone would not: it ends the
// session, and the connection under it would stay.
func NewHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		Protocols:         h2cProtocols(),
		HTTP2: &http.HTTP2Config{
			SendPingTimeout:  connectionProbe,
			PingTimeout:      connectionProbe,
			WriteByteTimeout: connectionProbe,
		},
	}
}

// h2cProtocols enables HTTP/1.1 and unencrypted HTTP/2 (h2c). A session stream needs HTTP/2; the
// TLS in front of a shard ends at a proxy.
func h2cProtocols() *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)

	return p
}
