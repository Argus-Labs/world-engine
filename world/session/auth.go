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

	"github.com/MicahParks/jwkset"
	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"

	"github.com/argus-labs/world-engine/internal/playerauth"
	"github.com/argus-labs/world-engine/world"
)

var (
	// ErrUnauthorized reports an invalid or expired token (maps to WS 4003 / EndUnauthorized).
	ErrUnauthorized = errors.New("session: unauthorized")
	// ErrAuthUnavailable reports a transient auth backend error (e.g. JWKS fetch timeout).
	ErrAuthUnavailable = errors.New("session: auth unavailable")
	// ErrAuthRejected reports a permanently malformed or forbidden auth request (WS 4008 / EndFailed).
	ErrAuthRejected = errors.New("session: auth rejected")
)

// Authenticator validates first-message ClientHello credentials and returns the caller's [world.Identity].
type Authenticator interface {
	Authenticate(ctx context.Context, authToken, devPlayer string) (world.Identity, error)
}

// AuthMode selects the shard's built-in authenticator.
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

// String returns the mode name ("ARGUS" or "DEV").
func (a AuthMode) String() string {
	switch a {
	case AuthModeArgus:
		return argusAuthModeString
	case AuthModeDev:
		return devAuthModeString
	case AuthModeUndefined:
		return undefinedAuthModeString
	default:
		return undefinedAuthModeString
	}
}

// IsValid reports whether a is ARGUS or DEV.
func (a AuthMode) IsValid() bool {
	return a == AuthModeArgus || a == AuthModeDev
}

// ParseAuthMode parses s case-insensitively into an [AuthMode].
func ParseAuthMode(s string) (AuthMode, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case argusAuthModeString:
		return AuthModeArgus, nil
	case devAuthModeString:
		return AuthModeDev, nil
	default:
		return AuthModeUndefined, fmt.Errorf("invalid auth mode: %s", s)
	}
}

const (
	unknownKIDRefreshEvery = 2 * time.Second
	keyWait                = 3 * time.Second
	jwksTimeout            = 3 * time.Second
	maxInFlightWaiters     = 15
)

type refreshCall struct {
	done    chan struct{}
	err     error
	waiters int
}

// ArgusAuthenticator verifies EdDSA JWTs issued by Argus Auth via background & on-demand JWKS refresh.
type ArgusAuthenticator struct {
	parser          *jwt.Parser
	keyfunc         keyfunc.Keyfunc
	refresh         func() error
	signatures      *signatureCache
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

// NewArgusAuthenticator initializes JWKS verification against argusAuthURL for gameID ("owner/name").
func NewArgusAuthenticator(argusAuthURL, gameID string, log zerolog.Logger) (*ArgusAuthenticator, error) {
	if argusAuthURL == "" {
		return nil, errors.New("argus auth URL cannot be empty")
	}

	if owner, name, ok := strings.Cut(gameID, "/"); !ok || owner == "" || name == "" ||
		strings.Contains(name, "/") || strings.ContainsFunc(gameID, unicode.IsSpace) {
		return nil, fmt.Errorf("argus auth game ID %q must have the form <owner>/<name>", gameID)
	}

	root, err := playerauth.BaseURL(argusAuthURL)
	if err != nil {
		return nil, fmt.Errorf("argus auth URL %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	keyfn, refresh, err := argusKeys(ctx, root+"/auth/jwks", log, time.Hour)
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
		refreshEvery: unknownKIDRefreshEvery,
		log:          log,
		cancel:       cancel,
	}, nil
}

// Close stops background JWKS refreshes.
func (a *ArgusAuthenticator) Close() {
	a.refreshMu.Lock()
	a.closed = true
	a.refreshMu.Unlock()

	if a.cancel != nil {
		a.cancel()
	}

	a.refreshWG.Wait()
}

// Authenticate validates the ClientHello authToken JWT and returns the subject as a [world.Identity].
func (a *ArgusAuthenticator) Authenticate(ctx context.Context, authToken, _ string) (world.Identity, error) {
	jwtString := strings.TrimSpace(authToken)
	if jwtString == "" {
		return "", fmt.Errorf("%w: auth token required", ErrUnauthorized)
	}

	claims := &jwt.RegisteredClaims{}
	token, err := a.parser.ParseWithClaims(jwtString, claims, a.key(ctx))

	switch {
	case errors.Is(err, errKeysUnavailable):
		a.log.Debug().Err(err).Msg("signing keys unavailable")
		return "", fmt.Errorf("%w: signing keys unavailable", ErrAuthUnavailable)
	case err == nil && !token.Valid:
		err = errors.New("token is not valid")
	case err == nil && strings.TrimSpace(claims.Subject) == "":
		err = errors.New("token has no subject")
	}

	if err != nil {
		a.log.Debug().Err(err).Msg("refused token")
		return "", fmt.Errorf("%w: invalid token", ErrUnauthorized)
	}

	return world.Identity(claims.Subject), nil
}

var (
	errKeysUnavailable = errors.New("signing keys unavailable")
	errRetryRefresh    = errors.New("retry signing key refresh")
)

func (a *ArgusAuthenticator) key(ctx context.Context) jwt.Keyfunc {
	local := a.keyfunc.KeyfuncCtx(ctx)

	return func(token *jwt.Token) (any, error) {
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
			return nil, fmt.Errorf("%w: %w", errKeysUnavailable, err)
		}
	}
}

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
			return refreshStep{err: fmt.Errorf("%w: refresh in progress", errKeysUnavailable)}, true
		}

		a.inFlight.waiters++

		return refreshStep{call: a.inFlight}, true
	}

	if key, err := local(token); !errors.Is(err, jwkset.ErrKeyNotFound) {
		return refreshStep{key: key, err: err}, true
	}

	if err := waitCtx.Err(); err != nil {
		return refreshStep{err: fmt.Errorf("%w: %w", errKeysUnavailable, err)}, true
	}

	if a.closed {
		return refreshStep{err: fmt.Errorf("%w: closed", errKeysUnavailable)}, true
	}

	return refreshStep{}, false
}

func (a *ArgusAuthenticator) claimCooldownLocked(
	waitCtx context.Context, wait time.Duration, holdingCooldown *bool,
) refreshStep {
	if deadline, ok := waitCtx.Deadline(); ok && wait > time.Until(deadline) {
		a.releaseCooldownLocked(holdingCooldown)
		return refreshStep{err: fmt.Errorf("%w: %w", errKeysUnavailable, context.DeadlineExceeded)}
	}

	if !*holdingCooldown {
		if a.cooldownWaiting {
			return refreshStep{err: fmt.Errorf("%w: refresh scheduled", errKeysUnavailable)}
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
		return nil, fmt.Errorf("%w: %w", errKeysUnavailable, waitCtx.Err())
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

func argusKeys(
	ctx context.Context, url string, log zerolog.Logger, interval time.Duration,
) (keyfunc.Keyfunc, func() error, error) {
	opts := jwkset.HTTPClientStorageOptions{
		Client:      &http.Client{Timeout: jwksTimeout},
		HTTPTimeout: jwksTimeout,
		Storage:     jwkset.NewMemoryStorage(),
		RefreshErrorHandler: func(_ context.Context, err error) {
			log.Warn().Err(err).Str("url", url).Msg("Argus Auth JWKS fetch failed")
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

// DevAuthenticator accepts ClientHello.DevPlayer (or falls back to authToken) in local dev/tests.
type DevAuthenticator struct{}

var _ Authenticator = DevAuthenticator{}

// Authenticate returns devPlayer (or authToken if devPlayer is empty) as a [world.Identity].
func (DevAuthenticator) Authenticate(_ context.Context, authToken, devPlayer string) (world.Identity, error) {
	id := strings.TrimSpace(devPlayer)
	if id == "" {
		id = strings.TrimSpace(authToken)
	}

	if id == "" {
		return "", fmt.Errorf("%w: dev player ID is required", ErrUnauthorized)
	}

	return world.Identity(id), nil
}

// AuthFunc adapts a function to [Authenticator].
type AuthFunc func(ctx context.Context, authToken, devPlayer string) (world.Identity, error)

// Authenticate calls f.
func (f AuthFunc) Authenticate(ctx context.Context, authToken, devPlayer string) (world.Identity, error) {
	return f(ctx, authToken, devPlayer)
}
