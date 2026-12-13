package worldtoml

import (
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"

	"github.com/argus-labs/world-engine/cli/pkg/dnslabel"
)

var (
	validIdentifierPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	validPathPattern       = regexp.MustCompile(`^[A-Za-z0-9._/\-]+$`)
)

// normalizeAndValidateString normalizes a string by removing spaces and validates it contains only standard characters.
// Modifies the string in place and returns an error if the string contains special characters.
func normalizeAndValidateString(s *string, fieldName string) error {
	if s == nil {
		return eris.Errorf("%s cannot be nil", fieldName)
	}

	normalized := strings.ReplaceAll(*s, " ", "")
	if normalized == "" {
		return eris.Errorf("%s cannot be empty after removing spaces", fieldName)
	}

	if !validIdentifierPattern.MatchString(normalized) {
		return eris.Errorf(
			"%s contains invalid characters. Only alphanumeric characters, hyphens, and underscores are allowed",
			fieldName,
		)
	}

	*s = normalized

	return nil
}

// normalizeAndValidateCanonicalName requires a DNS-1123 label, for names that become k8s/Docker objects.
// A DNS-1123 label is at most dnslabel.MaxLength characters, so over-length values are rejected
// with a dedicated message rather than the misleading "invalid characters".
func normalizeAndValidateCanonicalName(s *string, fieldName string) error {
	if s == nil {
		return eris.Errorf("%s cannot be nil", fieldName)
	}

	v := strings.ReplaceAll(*s, " ", "")
	if v == "" {
		return eris.Errorf("%s cannot be empty after removing spaces", fieldName)
	}

	if len(v) > dnslabel.MaxLength {
		return eris.Errorf("%s is too long (max %d characters)", fieldName, dnslabel.MaxLength)
	}

	if !dnslabel.IsCanonical(v) {
		return eris.Errorf(
			"%s contains invalid characters. Only lowercase alphanumeric characters and hyphens are allowed (e.g. my-game)",
			fieldName,
		)
	}

	*s = v

	return nil
}

func validateLogLevel(logLevel, fieldName string) error {
	switch strings.ToLower(logLevel) {
	case zerolog.TraceLevel.String(),
		zerolog.DebugLevel.String(),
		zerolog.InfoLevel.String(),
		zerolog.WarnLevel.String(),
		zerolog.ErrorLevel.String():
		return nil
	}

	return eris.Errorf("log level must be one of: trace, debug, info, warn, error for %s", fieldName)
}

func validatePath(path string) error {
	if path == "" {
		return nil
	}

	trimmed := strings.TrimSpace(path)
	if trimmed != path {
		return eris.New("path cannot have spaces")
	}

	cleaned := filepath.ToSlash(filepath.Clean(trimmed))
	if !validPathPattern.MatchString(cleaned) {
		return eris.New("path contains invalid characters; allowed: letters, numbers, '/', '.', '_', '-'")
	}

	return nil
}

// validateAuth validates the [auth] section, defaulting a missing mode to dev auth.
func validateAuth(auth *Auth) error {
	switch auth.Mode {
	case "":
		auth.Mode = AuthModeDev
		return nil
	case AuthModeDev:
		return nil
	case AuthModeArgus:
	default:
		return eris.Errorf("world.toml: [auth].mode must be %q or %q (got %q)", AuthModeArgus, AuthModeDev, auth.Mode)
	}

	if auth.URL == "" {
		return eris.Errorf("world.toml: [auth].url is required when mode = %q", AuthModeArgus)
	}

	u, err := url.Parse(auth.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return eris.Errorf("world.toml: [auth].url must be an http or https URL (got %q)", auth.URL)
	}
	// World appends /auth/jwks to the string, so a query or fragment would land inside the path.
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return eris.Errorf("world.toml: [auth].url must not carry a query or fragment (got %q)", auth.URL)
	}

	auth.URL = strings.TrimRight(auth.URL, "/")

	return nil
}
