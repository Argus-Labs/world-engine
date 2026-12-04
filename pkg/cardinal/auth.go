package cardinal

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/authn"
	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rotisserie/eris"
	"golang.org/x/time/rate"
)

// -------------------------------------------------------------------------------------------------
// Authentication
// -------------------------------------------------------------------------------------------------

// PlayerID identifies an authenticated player: the subject of an Argus Auth token, or the
// X-Player-Id header in DEV auth mode. It is an alias of string, so it needs no conversion.
type PlayerID = string

// Player is the authenticated gameplay identity supplied to Cardinal handlers.
type Player struct {
	ID PlayerID
}

// AuthMode selects the authentication mode for the client-facing ConnectRPC service.
type AuthMode uint8

const (
	AuthModeUndefined AuthMode = iota
	AuthModeArgus
	AuthModeDev
)

const (
	argusAuthModeString     = "ARGUS"
	devAuthModeString       = "DEV"
	undefinedAuthModeString = "UNDEFINED"
)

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

func (a AuthMode) IsValid() bool {
	return a == AuthModeArgus || a == AuthModeDev
}

func ParseAuthMode(s string) (AuthMode, error) {
	switch strings.ToUpper(s) {
	case argusAuthModeString:
		return AuthModeArgus, nil
	case devAuthModeString:
		return AuthModeDev, nil
	default:
		return AuthModeUndefined, eris.Errorf("invalid auth mode: %s", s)
	}
}

func PlayerFromContext(ctx context.Context) *Player {
	info := authn.GetInfo(ctx)
	if info == nil {
		return nil
	}

	player, ok := info.(*Player)
	if !ok {
		return nil
	}

	return player
}

// -------------------------------------------------------------------------------------------------
// Argus Auth
// -------------------------------------------------------------------------------------------------

// ArgusAuthenticator authenticates game tokens issued by Argus Auth for one game. It re-fetches
// Argus Auth's JWKS in the background so keys added or rotated after startup are trusted, and
// keys retired from the JWKS stop being trusted. Close stops the background refresh goroutine.
type ArgusAuthenticator struct {
	audience string
	keyfunc  keyfunc.Keyfunc
	cancel   context.CancelFunc
}

// NewArgusAuthenticator fetches Argus Auth's signing keys and returns an authenticator that
// accepts only EdDSA game tokens with aud equal to gameID, an unexpired exp, and a non-empty sub.
// The JWKS is re-fetched in the background so key rotations by Argus Auth take effect without
// restarting the shard. Pass Authenticate to authn.NewMiddleware; call Close on shutdown.
func NewArgusAuthenticator(argusAuthURL, gameID string) (*ArgusAuthenticator, error) {
	return newArgusAuthenticator(argusAuthURL, gameID, refreshOptions{})
}

// Close stops the background JWKS refresh goroutine. It is safe to call multiple times and must
// be called when the authenticator is no longer in use, such as during shard shutdown.
func (a *ArgusAuthenticator) Close() {
	if a.cancel != nil {
		a.cancel()
	}
}

// Authenticate returns the *Player named by the request's bearer token. It satisfies
// authn.AuthFunc; every rejection is a connect.CodeUnauthenticated error.
func (a *ArgusAuthenticator) Authenticate(ctx context.Context, req *http.Request) (any, error) {
	jwtString, ok := authn.BearerToken(req)
	if !ok {
		return nil, authn.Errorf("Authorization header must be in format: 'Bearer <JWT>'")
	}

	claims := &jwt.RegisteredClaims{}
	// KeyfuncCtx binds the on-demand JWKS re-fetch to the request context so a
	// canceled/disconnected request stops waiting promptly instead of blocking for
	// up to the limiter's default wait window. The background refresh goroutine is
	// owned by the authenticator's lifetime context, not this request.
	token, err := jwt.ParseWithClaims(
		jwtString,
		claims,
		a.keyfunc.KeyfuncCtx(ctx),
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithAudience(a.audience),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, authn.Errorf("invalid JWT: %v", err)
	}

	if !token.Valid {
		return nil, authn.Errorf("JWT token is invalid")
	}

	if strings.TrimSpace(claims.Subject) == "" {
		return nil, authn.Errorf("JWT subject is required")
	}

	return &Player{ID: claims.Subject}, nil
}

// refreshOptions tunes the JWKS refresh behavior of an ArgusAuthenticator. The zero value uses the
// keyfunc library defaults: an hourly background refresh and a rate-limited on-demand re-fetch when
// a token with an unknown key ID arrives. Tests pass short durations to exercise refresh promptly.
type refreshOptions struct {
	// refreshInterval is the period between background JWKS refreshes. Zero means the library
	// default of one hour.
	refreshInterval time.Duration
	// refreshUnknownKIDEvery is the minimum interval between on-demand re-fetches triggered by a
	// token whose key ID is not in the local key set. Zero means the library default of five
	// minutes.
	refreshUnknownKIDEvery time.Duration
}

// newArgusAuthenticator is the constructor behind NewArgusAuthenticator (called with the default
// options) and is also used by tests with short refresh intervals. It preserves fail-fast startup:
// if the first JWKS fetch fails, it returns an error instead of starting with an empty key set.
// NewDefaultOverrideCtx launches the refresh goroutine before the first fetch, so the context is
// cancelled on error to avoid leaking that goroutine.
func newArgusAuthenticator(argusAuthURL, gameID string, opts refreshOptions) (*ArgusAuthenticator, error) {
	if argusAuthURL == "" {
		return nil, eris.New("argus auth URL cannot be empty")
	}
	// Argus Auth only issues tokens for game IDs of the form "a/b", so any other ID would reject
	// every token. Fail at startup instead.
	if owner, name, ok := strings.Cut(gameID, "/"); !ok || owner == "" || name == "" ||
		strings.Contains(name, "/") || strings.ContainsFunc(gameID, unicode.IsSpace) {
		return nil, eris.Errorf("argus auth game ID %q must have the form <owner>/<name>", gameID)
	}

	jwksURL := argusAuthURL + "/auth/jwks"
	// NoErrorReturnFirstHTTPReq=false keeps fail-fast startup: the JWKS must be reachable to build
	// the initial key set. NewDefaultOverrideCtx still launches the refresh goroutine before the
	// first fetch, so the context below must be cancelled on error to avoid leaking that goroutine.
	noErrFirstReq := false
	// RateLimitWaitMax caps how long a single token validation waits on the on-demand
	// refresh limiter; matching the HTTP timeout keeps a canceled request from
	// blocking up to the limiter's default minute-long wait window.
	override := keyfunc.Override{
		Client:                    &http.Client{Timeout: 3 * time.Second},
		HTTPTimeout:               3 * time.Second,
		RateLimitWaitMax:          3 * time.Second,
		NoErrorReturnFirstHTTPReq: &noErrFirstReq,
	}
	if opts.refreshInterval > 0 {
		override.RefreshInterval = opts.refreshInterval
	}

	if opts.refreshUnknownKIDEvery > 0 {
		override.RefreshUnknownKID = rate.NewLimiter(rate.Every(opts.refreshUnknownKIDEvery), 1)
	}

	ctx, cancel := context.WithCancel(context.Background())

	keyfn, err := keyfunc.NewDefaultOverrideCtx(ctx, []string{jwksURL}, override)
	if err != nil {
		cancel()
		return nil, eris.Wrap(err, "failed to create keyfunc")
	}

	return &ArgusAuthenticator{
		audience: gameID,
		keyfunc:  keyfn,
		cancel:   cancel,
	}, nil
}

// -------------------------------------------------------------------------------------------------
// Dev Auth
// -------------------------------------------------------------------------------------------------

// devPlayerIDHeader names the caller's player ID in DEV auth mode.
const devPlayerIDHeader = "X-Player-Id"

type authenticatorDev struct{}

func (a authenticatorDev) authenticate(_ context.Context, req *http.Request) (any, error) {
	playerID := strings.TrimSpace(req.Header.Get(devPlayerIDHeader))
	if playerID == "" {
		return nil, authn.Errorf("%s header is required", devPlayerIDHeader)
	}

	return &Player{ID: playerID}, nil
}
