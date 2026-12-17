package worldtoml

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/argus-labs/world-engine/internal/playerauth"

	"github.com/argus-labs/world-engine/cli/internal/dnslabel"
)

const (
	logLevelTrace = "trace"
	logLevelDebug = "debug"
	logLevelInfo  = "info"
	logLevelWarn  = "warn"
	logLevelError = "error"
)

var (
	validIdentifierPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	validPathPattern       = regexp.MustCompile(`^[A-Za-z0-9._/\-]+$`)
)

// normalizeAndValidateString normalizes a string by removing spaces and validates it contains only standard characters.
// Modifies the string in place and returns an error if the string contains special characters.
func normalizeAndValidateString(s *string, fieldName string) error {
	if s == nil {
		return fmt.Errorf("%s cannot be nil", fieldName)
	}

	normalized := strings.ReplaceAll(*s, " ", "")
	if normalized == "" {
		return fmt.Errorf("%s cannot be empty after removing spaces", fieldName)
	}

	if !validIdentifierPattern.MatchString(normalized) {
		return fmt.Errorf(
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
		return fmt.Errorf("%s cannot be nil", fieldName)
	}

	v := strings.ReplaceAll(*s, " ", "")
	if v == "" {
		return fmt.Errorf("%s cannot be empty after removing spaces", fieldName)
	}

	if len(v) > dnslabel.MaxLength {
		return fmt.Errorf("%s is too long (max %d characters)", fieldName, dnslabel.MaxLength)
	}

	if !dnslabel.IsCanonical(v) {
		return fmt.Errorf(
			"%s contains invalid characters. Only lowercase alphanumeric characters and hyphens are allowed (e.g. my-game)",
			fieldName,
		)
	}

	*s = v

	return nil
}

func validateLogLevel(logLevel, fieldName string) error {
	switch strings.ToLower(logLevel) {
	case logLevelTrace, logLevelDebug, logLevelInfo, logLevelWarn, logLevelError:
		return nil
	}

	return fmt.Errorf("log level must be one of: trace, debug, info, warn, error for %s", fieldName)
}

// validatePath enforces that shard and service paths in world.toml are local
// relative paths inside the project directory (rejecting absolute paths and
// ".." parent-directory traversal).
func validatePath(path string) error {
	if path == "" {
		return nil
	}

	trimmed := strings.TrimSpace(path)
	if trimmed != path {
		return errors.New("path cannot have spaces")
	}

	cleaned := filepath.Clean(trimmed)
	if !filepath.IsLocal(cleaned) {
		return errors.New("path must be a relative path inside the project")
	}

	slashed := filepath.ToSlash(cleaned)
	if !validPathPattern.MatchString(slashed) {
		return errors.New("path contains invalid characters; allowed: letters, numbers, '/', '.', '_', '-'")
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
		return fmt.Errorf("world.toml: [auth].mode must be %q or %q (got %q)", AuthModeArgus, AuthModeDev, auth.Mode)
	}

	if auth.URL == "" {
		return fmt.Errorf("world.toml: [auth].url is required when mode = %q", AuthModeArgus)
	}

	root, err := playerauth.BaseURL(auth.URL)
	if err != nil {
		return fmt.Errorf("world.toml: [auth].url: %w", err)
	}

	auth.URL = root

	return nil
}
