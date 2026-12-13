// Package playerauth holds the player authentication conventions shared by
// project configuration, CLI clients and the session service.
package playerauth

import (
	"errors"
	"net/url"
	"strings"
)

// DevPlayerIDHeader names the player on a development server.
const DevPlayerIDHeader = "X-Player-Id"

// BaseURL validates the Argus service root before the session service appends /auth/jwks.
func BaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", errors.New("must be an http or https URL without embedded credentials")
	}

	if u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return "", errors.New("must not carry a query or fragment")
	}

	return strings.TrimRight(raw, "/"), nil
}
