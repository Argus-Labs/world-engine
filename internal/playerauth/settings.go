// Package playerauth holds the player authentication conventions shared by
// project configuration, CLI clients and the session service.
package playerauth

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// DevPlayerIDHeader names the player on a development server.
const DevPlayerIDHeader = "X-Player-Id"

// BaseURL validates the Argus service root before the session service appends /auth/jwks.
func BaseURL(raw string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsSpace) {
		return "", errors.New("must not contain whitespace")
	}

	u, err := url.Parse(raw)
	if err != nil || !validSchemeAndHost(u) {
		return "", errors.New("must be an http or https URL without embedded credentials")
	}

	if err := validatePort(u); err != nil {
		return "", err
	}

	if u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return "", errors.New("must not carry a query or fragment")
	}

	return strings.TrimRight(raw, "/"), nil
}

func validSchemeAndHost(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil
}

func validatePort(u *url.URL) error {
	port := u.Port()
	if port == "" {
		return nil
	}

	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return errors.New("must have a valid port number")
	}

	return nil
}
