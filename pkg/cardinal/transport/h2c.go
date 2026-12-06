package transport

import "net/http"

// h2cProtocols enables HTTP/1.1 and unencrypted HTTP/2 (h2c). A session stream needs HTTP/2; the
// TLS in front of a shard ends at a proxy.
func h2cProtocols() *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)

	return p
}
