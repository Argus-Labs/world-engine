package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/MicahParks/jwkset"
	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"

	"github.com/argus-labs/world-engine/internal/playerauth"
	"github.com/argus-labs/world-engine/world"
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
	// keyWait is how long a token with an unknown key ID may wait for an in-flight or next
	// scheduled JWKS fetch. It is longer than unknownKIDRefreshEvery, so a token that finds the
	// last fetch just spent can wait for the next one. Concurrent callers share an in-flight
	// fetch, at most one caller waits out the cooldown between fetches, and any other caller that
	// would wait behind a scheduled cooldown or past keyWait is put off ("unavailable") at once.
	keyWait = 3 * time.Second
	// jwksTimeout bounds one fetch of the JWKS.
	jwksTimeout = 3 * time.Second
	// maxInFlightWaiters bounds how many unknown-KID followers may wait on one in-flight JWKS
	// fetch. It lets concurrent legitimate clients coalesce during a key rotation while shedding
	// unknown-KID floods immediately when the JWKS endpoint is slow.
	maxInFlightWaiters = 15
)

type refreshCall struct {
	done    chan struct{}
	err     error
	waiters int // Guarded by ArgusAuthenticator.refreshMu.
}

// ArgusAuthenticator authenticates game tokens issued by Argus Auth for one game. It re-fetches
// Argus Auth's JWKS in the background so keys added or rotated after startup are trusted, and
// keys retired from the JWKS stop being trusted. Close stops the background refresh goroutine.
type ArgusAuthenticator struct {
	parser     *jwt.Parser
	keyfunc    keyfunc.Keyfunc
	refresh    func() error
	signatures *signatureCache
	// refreshMu coalesces and paces on-demand JWKS fetches set off by tokens with unknown key IDs:
	// concurrent callers share one in-flight fetch, consecutive fetches are at least refreshEvery
	// apart, and at most one caller waits out the cooldown between fetches.
	refreshMu       sync.Mutex
	refreshEvery    time.Duration
	lastFetch       time.Time
	inFlight        *refreshCall
	cooldownWaiting bool
	closed          bool
	refreshWG       sync.WaitGroup
	log             zerolog.Logger
	cancel          context.CancelFunc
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

// Close stops the background JWKS refresh goroutine and any in-flight on-demand refresh. It is
// safe to call multiple times and must be called when the authenticator is no longer in use, such
// as during shard shutdown.
func (a *ArgusAuthenticator) Close() {
	a.refreshMu.Lock()
	a.closed = true
	a.refreshMu.Unlock()

	if a.cancel != nil {
		a.cancel()
	}

	a.refreshWG.Wait()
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

	claims := &jwt.RegisteredClaims{}
	token, err := a.parser.ParseWithClaims(jwtString, claims, a.key(ctx))

	switch {
	case errors.Is(err, errKeysUnavailable):
		a.log.Debug().Err(err).Msg("a token's signing key could not be looked up")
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

var (
	errKeysUnavailable = errors.New("signing keys unavailable")
	errRetryRefresh    = errors.New("retry signing key refresh")
)

// Read one key from the local set. Only a missing ID needs a fetch. Another
// request or the periodic refresh may have installed it while we waited.
func (a *ArgusAuthenticator) key(ctx context.Context) jwt.Keyfunc {
	local := a.keyfunc.KeyfuncCtx(ctx)

	return func(token *jwt.Token) (any, error) {
		// The parser has already selected the allowed algorithm. Wrap only
		// this token's verifier, leaving the process-wide registry alone.
		if token.Method == jwt.SigningMethodEdDSA {
			token.Method = a.signatures
		}

		key, err := local(token)
		if !errors.Is(err, jwkset.ErrKeyNotFound) {
			return key, err
		}

		return a.refreshKey(ctx, local, token)
	}
}

type refreshStep struct {
	call   *refreshCall
	leader bool
	wait   time.Duration
	key    any
	err    error
}

// refreshKey coalesces concurrent unknown-KID lookups onto a single in-flight JWKS fetch and
// paces consecutive fetches by refreshEvery, bounded by keyWait. At most one caller waits out a
// cooldown for the next fetch; any other caller arriving during cooldown is shed immediately with
// errKeysUnavailable.
//
// A follower joining a fetch that was already in flight before it arrived accepts the key if that
// fetch loads it, but on a miss retries for a fetch started after its arrival (or is shed with
// errKeysUnavailable) so a stale pre-rotation fetch never rejects a valid rotated key as
// unauthenticated.
func (a *ArgusAuthenticator) refreshKey(
	ctx context.Context, local jwt.Keyfunc, token *jwt.Token,
) (any, error) {
	waitCtx, cancel := context.WithTimeout(ctx, keyWait)
	defer cancel()

	var holdingCooldown bool

	defer func() {
		if holdingCooldown {
			a.refreshMu.Lock()
			a.cooldownWaiting = false
			a.refreshMu.Unlock()
		}
	}()

	for {
		step := a.joinOrStartRefresh(waitCtx, local, token, &holdingCooldown)
		if step.call != nil {
			key, err := a.awaitRefresh(waitCtx, step.call, step.leader, local, token)
			if !errors.Is(err, errRetryRefresh) {
				return key, err
			}

			continue
		}

		if step.wait == 0 {
			return step.key, step.err
		}

		if err := waitCooldown(waitCtx, step.wait); err != nil {
			return nil, fmt.Errorf("%w: waiting for a refresh: %w", errKeysUnavailable, err)
		}
	}
}

// joinOrStartRefresh joins an in-flight refresh, claims the single cooldown waiter slot (shedding
// excess callers immediately), or starts a fresh fetch asynchronously so the leader also respects
// caller context cancellation.
func (a *ArgusAuthenticator) joinOrStartRefresh(
	waitCtx context.Context, local jwt.Keyfunc, token *jwt.Token, holdingCooldown *bool,
) refreshStep {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()

	if step, done := a.tryReuseOrRejectLocked(waitCtx, local, token); done {
		a.releaseCooldownLocked(holdingCooldown)

		return step
	}

	if !a.lastFetch.IsZero() {
		if wait := a.refreshEvery - time.Since(a.lastFetch); wait > 0 {
			return a.claimCooldownLocked(waitCtx, wait, holdingCooldown)
		}
	}

	a.releaseCooldownLocked(holdingCooldown)

	call := &refreshCall{done: make(chan struct{})}
	a.inFlight = call
	a.lastFetch = time.Now()
	a.refreshWG.Go(func() { a.runRefresh(call) })

	return refreshStep{call: call, leader: true}
}

func (a *ArgusAuthenticator) tryReuseOrRejectLocked(
	waitCtx context.Context, local jwt.Keyfunc, token *jwt.Token,
) (refreshStep, bool) {
	if a.inFlight != nil {
		if a.inFlight.waiters >= maxInFlightWaiters {
			return refreshStep{err: fmt.Errorf("%w: refresh already in progress", errKeysUnavailable)}, true
		}

		a.inFlight.waiters++

		return refreshStep{call: a.inFlight}, true
	}

	if key, err := local(token); !errors.Is(err, jwkset.ErrKeyNotFound) {
		return refreshStep{key: key, err: err}, true
	}

	if err := waitCtx.Err(); err != nil {
		return refreshStep{err: fmt.Errorf("%w: waiting for a refresh: %w", errKeysUnavailable, err)}, true
	}

	if a.closed {
		return refreshStep{err: fmt.Errorf("%w: authenticator closed", errKeysUnavailable)}, true
	}

	return refreshStep{}, false
}

func (a *ArgusAuthenticator) claimCooldownLocked(
	waitCtx context.Context, wait time.Duration, holdingCooldown *bool,
) refreshStep {
	if deadline, ok := waitCtx.Deadline(); ok && wait > time.Until(deadline) {
		a.releaseCooldownLocked(holdingCooldown)

		return refreshStep{
			err: fmt.Errorf("%w: waiting for a refresh: %w", errKeysUnavailable, context.DeadlineExceeded),
		}
	}

	if !*holdingCooldown {
		if a.cooldownWaiting {
			return refreshStep{err: fmt.Errorf("%w: refresh already scheduled", errKeysUnavailable)}
		}

		a.cooldownWaiting = true
		*holdingCooldown = true
	}

	return refreshStep{wait: wait}
}

func (a *ArgusAuthenticator) releaseCooldownLocked(holdingCooldown *bool) {
	if *holdingCooldown {
		a.cooldownWaiting = false
		*holdingCooldown = false
	}
}

func (a *ArgusAuthenticator) runRefresh(call *refreshCall) {
	defer func() {
		a.refreshMu.Lock()
		if a.inFlight == call {
			a.inFlight = nil
		}
		a.refreshMu.Unlock()
		close(call.done)
	}()

	call.err = a.refresh()
}

func (a *ArgusAuthenticator) awaitRefresh(
	waitCtx context.Context, call *refreshCall, leader bool, local jwt.Keyfunc, token *jwt.Token,
) (any, error) {
	if !leader {
		defer func() {
			a.refreshMu.Lock()
			call.waiters--
			a.refreshMu.Unlock()
		}()
	}

	select {
	case <-call.done:
	case <-waitCtx.Done():
		return nil, fmt.Errorf("%w: waiting for a refresh: %w", errKeysUnavailable, waitCtx.Err())
	}

	if key, err := local(token); !errors.Is(err, jwkset.ErrKeyNotFound) {
		return key, err
	}

	if call.err != nil {
		return nil, fmt.Errorf("%w: %w", errKeysUnavailable, call.err)
	}

	if !leader {
		return nil, errRetryRefresh
	}

	return nil, jwkset.ErrKeyNotFound
}

func waitCooldown(waitCtx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-waitCtx.Done():
		return waitCtx.Err()
	}
}

// refreshOptions tunes the JWKS refresh behavior of an ArgusAuthenticator. The zero value is the
// production behavior: keyfunc's hourly background refresh, and a fetch every
// unknownKIDRefreshEvery at most when tokens with unknown key IDs arrive. Tests pass short
// durations to exercise refresh promptly.
type refreshOptions struct {
	// refreshInterval is the period between background JWKS refreshes. Zero means one hour.
	refreshInterval time.Duration
	// refreshUnknownKIDEvery is the minimum interval between on-demand re-fetches triggered by a
	// token whose key ID is not in the local key set. Zero means unknownKIDRefreshEvery.
	refreshUnknownKIDEvery time.Duration
}

// newArgusAuthenticator is the constructor behind NewArgusAuthenticator (called with the default
// options) and is also used by tests with short refresh intervals. It preserves fail-fast startup:
// if the first JWKS fetch fails, it returns an error instead of starting with an empty key set.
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

	ctx, cancel := context.WithCancel(context.Background())

	keyfn, refresh, err := argusKeys(ctx, root+"/auth/jwks", log, opts.refreshInterval)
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
		keyfunc:      keyfn,
		signatures:   new(signatureCache),
		refresh:      refresh,
		refreshEvery: every,
		log:          log,
		cancel:       cancel,
	}, nil
}

// Startup, periodic refresh and on-demand refresh replace the same in-memory
// set. A one-off fetch uses the authenticator's context bounded by jwksTimeout
// and starts no background work.
func argusKeys(
	ctx context.Context, url string, log zerolog.Logger, interval time.Duration,
) (keyfunc.Keyfunc, func() error, error) {
	if interval <= 0 {
		interval = time.Hour
	}

	opts := jwkset.HTTPClientStorageOptions{
		Client:      &http.Client{Timeout: jwksTimeout},
		HTTPTimeout: jwksTimeout,
		Storage:     jwkset.NewMemoryStorage(),
		RefreshErrorHandler: func(_ context.Context, err error) {
			log.Warn().Err(err).Str("url", url).
				Msg("Argus Auth's JWKS could not be fetched: the shard keeps the keys it has")
		},
	}

	fetch := func(ctx context.Context, every time.Duration) error {
		cfg := opts
		cfg.Ctx, cfg.RefreshInterval = ctx, every
		_, err := jwkset.NewStorageFromHTTP(url, cfg)

		return err
	}

	if err := fetch(ctx, interval); err != nil {
		return nil, nil, err
	}

	keys, err := keyfunc.New(keyfunc.Options{Ctx: ctx, Storage: opts.Storage})
	if err != nil {
		return nil, nil, err
	}

	refresh := func() error {
		fetchCtx, cancel := context.WithTimeout(ctx, jwksTimeout)
		defer cancel()

		err := fetch(fetchCtx, 0)
		if err != nil {
			opts.RefreshErrorHandler(fetchCtx, err)
		}

		return err
	}

	return keys, refresh, nil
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
