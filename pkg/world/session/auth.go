package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"golang.org/x/time/rate"

	"github.com/argus-labs/world-engine/internal/playerauth"
	"github.com/argus-labs/world-engine/pkg/world"
)

// Authenticator names the player on each request. Open authenticates the stream
// once. Subscribe and each separate Send request authenticate independently.
type Authenticator interface {
	// Authenticate returns the identity a request speaks for. It decides from the request's
	// headers and must not read the body: the server reads that itself, when the answer is a
	// refusal as well. Every refusal is an error with the Connect code "unauthenticated", which
	// tells a client not to come back with the same credentials; an error that is no Connect
	// error is sent as that. An authenticator that cannot decide now, and wants the client back,
	// returns "unavailable".
	Authenticate(ctx context.Context, req *http.Request) (world.Identity, error)
}

// AuthMode selects the authenticator of the client-facing service.
type AuthMode uint8

// Authentication modes.
const (
	AuthModeUndefined AuthMode = iota
	// AuthModeArgus verifies game tokens issued by Argus Auth.
	AuthModeArgus
	// AuthModeDev trusts the X-Player-Id header. It is for development.
	AuthModeDev
)

const (
	argusAuthModeString     = "ARGUS"
	devAuthModeString       = "DEV"
	undefinedAuthModeString = "UNDEFINED"
)

// String returns the mode as WORLD_AUTH_MODE spells it.
func (a AuthMode) String() string {
	switch a {
	case AuthModeUndefined:
		return undefinedAuthModeString
	case AuthModeArgus:
		return argusAuthModeString
	case AuthModeDev:
		return devAuthModeString
	default:
		return undefinedAuthModeString
	}
}

// IsValid reports whether the mode names an authenticator.
func (a AuthMode) IsValid() bool {
	return a == AuthModeArgus || a == AuthModeDev
}

// ParseAuthMode parses a mode, in any letter case.
func ParseAuthMode(s string) (AuthMode, error) {
	switch strings.ToUpper(s) {
	case argusAuthModeString:
		return AuthModeArgus, nil
	case devAuthModeString:
		return AuthModeDev, nil
	default:
		return AuthModeUndefined, fmt.Errorf("invalid auth mode: %s", s)
	}
}

// IdentityFromContext returns the identity the authenticator gave the request a handler is
// serving.
func IdentityFromContext(ctx context.Context) (world.Identity, bool) {
	id, ok := authn.GetInfo(ctx).(world.Identity)

	return id, ok && id != ""
}

// -------------------------------------------------------------------------------------------------
// Argus Auth
// -------------------------------------------------------------------------------------------------

const (
	// unknownKIDRefreshEvery spaces the JWKS fetches that tokens with key IDs the shard does not
	// hold set off. Anyone can send such a token, so no pacing keeps one caller from taking every
	// fetch. What keeps it from locking out a rotated key is that each fetch replaces the whole key
	// set: the first fetch after Argus Auth publishes a key, whoever set it off, teaches the shard
	// that key for everybody. A valid token signed by a new key is put off ("unavailable") for
	// about one interval after the rotation, and never refused. The cost falls on Argus Auth: while
	// such tokens keep coming, each shard fetches the JWKS every 2 s, 1,800 times an hour, where
	// keyfunc's default of one fetch per 5 min made 12 and let one token lock out a new key for 5
	// min. Otherwise a shard fetches it hourly and once per rotation.
	unknownKIDRefreshEvery = 2 * time.Second
	// keyWait is how long a token with an unknown key ID waits for its fetch. It is longer than
	// unknownKIDRefreshEvery, so a token that finds the last fetch just spent waits for the next
	// one. Only when more callers queue ahead of it than keyWait covers is it put off, at once and
	// without taking a fetch.
	keyWait = 3 * time.Second
	// jwksTimeout bounds one fetch of the JWKS.
	jwksTimeout = 3 * time.Second
)

// ArgusAuthenticator authenticates game tokens issued by Argus Auth for one game. It re-fetches
// Argus Auth's JWKS in the background so keys added or rotated after startup are trusted, and
// keys retired from the JWKS stop being trusted. Close stops the background refresh goroutine.
type ArgusAuthenticator struct {
	parser  *jwt.Parser
	keyfunc keyfunc.Keyfunc
	// refreshes paces the fetches set off by tokens with unknown key IDs: see
	// unknownKIDRefreshEvery.
	refreshes *rate.Limiter
	log       zerolog.Logger
	cancel    context.CancelFunc
}

var _ Authenticator = (*ArgusAuthenticator)(nil)

// NewArgusAuthenticator fetches Argus Auth's signing keys and returns an authenticator that
// accepts only EdDSA game tokens with aud equal to gameID, an unexpired exp, and a non-empty sub.
// The JWKS is re-fetched in the background so key rotations by Argus Auth take effect without
// restarting the shard. Why it refuses a token, and failed fetches, go to log. Call Close on
// shutdown.
func NewArgusAuthenticator(argusAuthURL, gameID string, log zerolog.Logger) (*ArgusAuthenticator, error) {
	return newArgusAuthenticator(argusAuthURL, gameID, log, refreshOptions{})
}

// Close stops the background JWKS refresh goroutine. It is safe to call multiple times and must
// be called when the authenticator is no longer in use, such as during shard shutdown.
func (a *ArgusAuthenticator) Close() {
	if a.cancel != nil {
		a.cancel()
	}
}

// Authenticate returns the player named by the request's bearer token, as
// world.PlayerIdentity of the token's subject. It refuses a token with the
// connect.CodeUnauthenticated error "invalid token", and logs why at debug level. A token
// signed by a key the shard does not hold, when the JWKS cannot be fetched now, is neither
// accepted nor refused: the error has connect.CodeUnavailable, and the client may come back.
func (a *ArgusAuthenticator) Authenticate(ctx context.Context, req *http.Request) (world.Identity, error) {
	jwtString, ok := authn.BearerToken(req)
	if !ok {
		return "", authn.Errorf("Authorization header must be in format: 'Bearer <JWT>'")
	}

	lookup := &keyLookup{}
	claims := &jwt.RegisteredClaims{}
	token, err := a.parser.ParseWithClaims(jwtString, claims, a.key(ctx, lookup))

	switch {
	case err != nil && lookup.err != nil:
		a.log.Debug().Err(lookup.err).Msg("a token's signing key could not be looked up")
		return "", connect.NewError(connect.CodeUnavailable, errors.New("tokens cannot be checked now"))
	case err == nil && !token.Valid:
		err = errors.New("the token is not valid")
	case err == nil && strings.TrimSpace(claims.Subject) == "":
		err = errors.New("the token has no subject")
	}

	if err != nil {
		a.log.Debug().Err(err).Msg("refused a token")
		return "", authn.Errorf("invalid token")
	}

	return world.PlayerIdentity(claims.Subject), nil
}

// keyLookup is why the signing key of one request's token could not be looked up, when it could
// not. It is written on the goroutine that parses the token.
type keyLookup struct {
	err error
}

// keyLookupKey is the context key of the request's keyLookup, which the JWKS fetch it sets off
// reports a failure to.
type keyLookupKey struct{}

// key returns the jwt.Keyfunc of one request. A token with a key ID the shard does not hold
// waits its turn for a JWKS fetch, for up to keyWait: see unknownKIDRefreshEvery. The fetch is
// bound to the request's context, so a client that goes away does not leave it running.
func (a *ArgusAuthenticator) key(ctx context.Context, lookup *keyLookup) jwt.Keyfunc {
	ctx = context.WithValue(ctx, keyLookupKey{}, lookup)
	key := a.keyfunc.KeyfuncCtx(ctx)

	return func(token *jwt.Token) (any, error) {
		if kid, ok := token.Header["kid"].(string); ok && !a.holds(ctx, kid) {
			if err := a.awaitFetch(ctx); err != nil {
				lookup.err = fmt.Errorf("no JWKS fetch for key ID %q within %v: %w", kid, keyWait, err)
				return nil, lookup.err
			}
		}

		return key(token)
	}
}

// awaitFetch waits up to keyWait for a token's turn to set off a JWKS fetch. A turn further off
// is refused at once.
func (a *ArgusAuthenticator) awaitFetch(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, keyWait)
	defer cancel()

	return a.refreshes.Wait(ctx)
}

// holds reports whether the shard holds a key with the given ID, without fetching the JWKS.
func (a *ArgusAuthenticator) holds(ctx context.Context, kid string) bool {
	keys, err := a.keyfunc.Storage().KeyReadAll(ctx)
	if err != nil {
		return false
	}

	for _, key := range keys {
		if key.Marshal().KID == kid {
			return true
		}
	}

	return false
}

// refreshOptions tunes the JWKS refresh behavior of an ArgusAuthenticator. The zero value is the
// production behavior: keyfunc's hourly background refresh, and a fetch every
// unknownKIDRefreshEvery at most when tokens with unknown key IDs arrive. Tests pass short
// durations to exercise refresh promptly.
type refreshOptions struct {
	// refreshInterval is the period between background JWKS refreshes. Zero means the library
	// default of one hour.
	refreshInterval time.Duration
	// refreshUnknownKIDEvery is the minimum interval between on-demand re-fetches triggered by a
	// token whose key ID is not in the local key set. Zero means unknownKIDRefreshEvery.
	refreshUnknownKIDEvery time.Duration
}

// newArgusAuthenticator is the constructor behind NewArgusAuthenticator (called with the default
// options) and is also used by tests with short refresh intervals. It preserves fail-fast startup:
// if the first JWKS fetch fails, it returns an error instead of starting with an empty key set.
// NewDefaultOverrideCtx launches the refresh goroutine before the first fetch, so the context is
// cancelled on error to avoid leaking that goroutine.
func newArgusAuthenticator(
	argusAuthURL, gameID string, log zerolog.Logger, opts refreshOptions,
) (*ArgusAuthenticator, error) {
	if argusAuthURL == "" {
		return nil, errors.New("argus auth URL cannot be empty")
	}
	// Argus Auth only issues tokens for game IDs of the form "a/b", so any other ID would reject
	// every token. Fail at startup instead.
	if owner, name, ok := strings.Cut(gameID, "/"); !ok || owner == "" || name == "" ||
		strings.Contains(name, "/") || strings.ContainsFunc(gameID, unicode.IsSpace) {
		return nil, fmt.Errorf("argus auth game ID %q must have the form <owner>/<name>", gameID)
	}

	every := unknownKIDRefreshEvery
	if opts.refreshUnknownKIDEvery > 0 {
		every = opts.refreshUnknownKIDEvery
	}

	root, err := playerauth.BaseURL(argusAuthURL)
	if err != nil {
		return nil, fmt.Errorf("argus auth URL %w", err)
	}

	jwksURL := root + "/auth/jwks"
	// NoErrorReturnFirstHTTPReq=false keeps fail-fast startup: the JWKS must be reachable to build
	// the initial key set. NewDefaultOverrideCtx still launches the refresh goroutine before the
	// first fetch, so the context below must be cancelled on error to avoid leaking that goroutine.
	noErrFirstReq := false

	override := keyfunc.Override{
		Client:      &http.Client{Timeout: jwksTimeout},
		HTTPTimeout: jwksTimeout,
		// keyfunc runs the fetch a token with an unknown key ID sets off under this deadline.
		RateLimitWaitMax:          jwksTimeout,
		NoErrorReturnFirstHTTPReq: &noErrFirstReq,
		// The authenticator paces those fetches itself (see key), so that it can tell a token it
		// had no fetch for from one whose key the JWKS does not have. Nil would mean keyfunc's
		// own limit of one per five minutes.
		RefreshUnknownKID: rate.NewLimiter(rate.Inf, 1),
		RefreshErrorHandlerFunc: func(string) func(context.Context, error) {
			return func(ctx context.Context, err error) {
				log.Warn().Err(err).Str("url", jwksURL).
					Msg("Argus Auth's JWKS could not be fetched: the shard keeps the keys it has")

				// A fetch that a token set off reports to its request.
				if lookup, ok := ctx.Value(keyLookupKey{}).(*keyLookup); ok {
					lookup.err = err
				}
			}
		},
	}
	if opts.refreshInterval > 0 {
		override.RefreshInterval = opts.refreshInterval
	}

	ctx, cancel := context.WithCancel(context.Background())

	keyfn, err := keyfunc.NewDefaultOverrideCtx(ctx, []string{jwksURL}, override)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create keyfunc: %w", err)
	}

	return &ArgusAuthenticator{
		parser: jwt.NewParser(
			jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
			jwt.WithAudience(gameID),
			jwt.WithExpirationRequired(),
		),
		keyfunc:   keyfn,
		refreshes: rate.NewLimiter(rate.Every(every), 1),
		log:       log,
		cancel:    cancel,
	}, nil
}

// -------------------------------------------------------------------------------------------------
// Dev Auth
// -------------------------------------------------------------------------------------------------

// DevPlayerIDHeader names the caller's player ID in DEV auth mode.
const DevPlayerIDHeader = playerauth.DevPlayerIDHeader

// DevAuthenticator trusts the X-Player-Id header: whoever sends it is that player. It is for
// development and tests, and must never face the internet.
type DevAuthenticator struct{}

var _ Authenticator = DevAuthenticator{}

// Authenticate returns the player the request's X-Player-Id header names.
func (DevAuthenticator) Authenticate(_ context.Context, req *http.Request) (world.Identity, error) {
	playerID := strings.TrimSpace(req.Header.Get(DevPlayerIDHeader))
	if playerID == "" {
		return "", authn.Errorf("%s header is required", DevPlayerIDHeader)
	}

	return world.PlayerIdentity(playerID), nil
}
