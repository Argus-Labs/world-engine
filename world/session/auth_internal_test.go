package session

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/goccy/go-json"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

func TestAuthenticatorArgusAcceptsGamePlayerToken(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	server := newAuthTestServer(t, publicKey)
	authenticator, err := NewArgusAuthenticator(server.URL, "argus/example", zerolog.Nop())
	require.NoError(t, err)
	t.Cleanup(authenticator.Close)

	token := signGameToken(t, privateKey, jwt.RegisteredClaims{
		Subject:   "player-123",
		Issuer:    server.URL + "/auth",
		Audience:  jwt.ClaimStrings{"argus/example"},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
	})
	player, err := authenticator.Authenticate(t.Context(), requestWithBearer(t, token))
	require.NoError(t, err)
	require.Equal(t, world.PlayerIdentity("player-123"), player)
}

func TestAuthenticatorArgusRejectsInvalidGameClaims(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, otherPrivateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	server := newAuthTestServer(t, publicKey)
	authenticator, err := NewArgusAuthenticator(server.URL, "argus/example", zerolog.Nop())
	require.NoError(t, err)
	t.Cleanup(authenticator.Close)

	validClaims := jwt.RegisteredClaims{
		Subject:   "player-123",
		Issuer:    server.URL + "/auth",
		Audience:  jwt.ClaimStrings{"argus/example"},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
	}
	for _, test := range []struct {
		name   string
		key    ed25519.PrivateKey
		claims jwt.RegisteredClaims
	}{
		{name: "untrusted signature", key: otherPrivateKey, claims: validClaims},
		{
			name: "wrong audience", key: privateKey,
			claims: jwt.RegisteredClaims{
				Subject: validClaims.Subject, Issuer: validClaims.Issuer,
				Audience: jwt.ClaimStrings{"argus/other"}, ExpiresAt: validClaims.ExpiresAt,
			},
		},
		{
			name: "missing audience", key: privateKey,
			claims: jwt.RegisteredClaims{
				Subject: validClaims.Subject, Issuer: validClaims.Issuer, ExpiresAt: validClaims.ExpiresAt,
			},
		},
		{
			name: "missing expiry",
			key:  privateKey,
			claims: jwt.RegisteredClaims{
				Subject: validClaims.Subject, Issuer: validClaims.Issuer, Audience: validClaims.Audience,
			},
		},
		{
			name: "expired",
			key:  privateKey,
			claims: jwt.RegisteredClaims{
				Subject:  validClaims.Subject,
				Issuer:   validClaims.Issuer,
				Audience: validClaims.Audience,
				ExpiresAt: jwt.NewNumericDate(
					time.Now().Add(-time.Minute),
				),
			},
		},
		{
			name: "missing subject",
			key:  privateKey,
			claims: jwt.RegisteredClaims{
				Issuer: validClaims.Issuer, Audience: validClaims.Audience, ExpiresAt: validClaims.ExpiresAt,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			token := signGameToken(t, test.key, test.claims)
			_, authErr := authenticator.Authenticate(t.Context(), requestWithBearer(t, token))
			requireInvalidToken(t, authErr)
		})
	}

	t.Run("non-EdDSA algorithm", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, validClaims)
		token.Header["kid"] = "test-key"
		signed, signErr := token.SignedString([]byte("test-secret"))
		require.NoError(t, signErr)
		_, authErr := authenticator.Authenticate(t.Context(), requestWithBearer(t, signed))
		requireInvalidToken(t, authErr)
	})
}

// A JWKS may publish a key without "alg", which keyfunc then accepts for any token algorithm.
// Only the EdDSA allowlist stops a token signed by such a non-EdDSA key.
func TestAuthenticatorArgusRejectsNonEdDSAKeyFromJWKS(t *testing.T) {
	publicKey, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	server := newAuthTestServer(t, publicKey, map[string]string{
		"kty": "RSA",
		"use": "sig",
		"kid": "rsa-key",
		"n":   base64.RawURLEncoding.EncodeToString(rsaKey.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.E)).Bytes()),
	})
	authenticator, err := NewArgusAuthenticator(server.URL, "argus/example", zerolog.Nop())
	require.NoError(t, err)
	t.Cleanup(authenticator.Close)

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Subject:   "player-123",
		Audience:  jwt.ClaimStrings{"argus/example"},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
	})
	token.Header["kid"] = "rsa-key"
	signed, err := token.SignedString(rsaKey)
	require.NoError(t, err)

	_, err = authenticator.Authenticate(t.Context(), requestWithBearer(t, signed))
	requireUnauthenticated(t, err)
}

func TestNewArgusAuthenticatorRejectsInvalidGameID(t *testing.T) {
	publicKey, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	server := newAuthTestServer(t, publicKey)

	for _, gameID := range []string{"", "example", "/example", "argus/", "argus/games/example", "argus/exa mple"} {
		_, err := NewArgusAuthenticator(server.URL, gameID, zerolog.Nop())
		require.ErrorContains(t, err, "must have the form <owner>/<name>", "game ID %q", gameID)
	}
}

// TestArgusAuthenticatorAcceptsNewKeyAfterRotation is the regression test for the original bug:
// the authenticator fetched the JWKS exactly once at startup, so a token signed by a key added
// afterward was rejected with "key not found". With the refresh-capable keyfunc, a token whose
// kid is unknown triggers an on-demand re-fetch, so the new key is accepted without a restart.
func TestArgusAuthenticatorAcceptsNewKeyAfterRotation(t *testing.T) {
	pubA, privA, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	keyA := ed25519JWK("key-a", pubA)
	keyB := ed25519JWK("key-b", pubB)

	server := newMutableJWKSServer(t, keyA)
	authenticator, err := NewArgusAuthenticator(server.URL, "argus/example", zerolog.Nop())
	require.NoError(t, err)
	t.Cleanup(authenticator.Close)

	// The key present at startup is trusted.
	tokA := signGameTokenWithKID(t, privA, "key-a", gameClaims("player-a"))
	player, err := authenticator.Authenticate(t.Context(), requestWithBearer(t, tokA))
	require.NoError(t, err)
	require.Equal(t, world.PlayerIdentity("player-a"), player)

	// Rotate: publish key-b alongside key-a (standard overlap window). Before the fix the
	// frozen key set never learned about key-b, so this token failed with "key not found".
	server.setKeys(keyA, keyB)

	tokB := signGameTokenWithKID(t, privB, "key-b", gameClaims("player-b"))
	player, err = authenticator.Authenticate(t.Context(), requestWithBearer(t, tokB))
	require.NoError(t, err)
	require.Equal(t, world.PlayerIdentity("player-b"), player)
}

// TestArgusAuthenticatorRejectsRetiredKeyAfterRotation covers the stale-trust half of the bug:
// once Argus Auth retires a key and the authenticator re-fetches, tokens signed by the retired
// key must stop being accepted. A short on-demand re-fetch interval keeps the test fast.
func TestArgusAuthenticatorRejectsRetiredKeyAfterRotation(t *testing.T) {
	pubA, privA, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	keyA := ed25519JWK("key-a", pubA)
	keyB := ed25519JWK("key-b", pubB)

	server := newMutableJWKSServer(t, keyA)
	authenticator, err := newArgusAuthenticator(server.URL, "argus/example", zerolog.Nop(), refreshOptions{
		refreshUnknownKIDEvery: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(authenticator.Close)

	// key-a is trusted while it is the only published key.
	tokA := signGameTokenWithKID(t, privA, "key-a", gameClaims("player-a"))
	player, err := authenticator.Authenticate(t.Context(), requestWithBearer(t, tokA))
	require.NoError(t, err)
	require.Equal(t, world.PlayerIdentity("player-a"), player)

	// Retire key-a: publish key-b only. A key-b token forces a re-fetch that replaces the local
	// key set with whatever the JWKS serves (now just key-b).
	server.setKeys(keyB)

	tokB := signGameTokenWithKID(t, privB, "key-b", gameClaims("player-b"))
	player, err = authenticator.Authenticate(t.Context(), requestWithBearer(t, tokB))
	require.NoError(t, err)
	require.Equal(t, world.PlayerIdentity("player-b"), player)

	// The retired key-a is gone from the local key set, so its tokens are now rejected. Before
	// the fix the static key set kept key-a forever and this token was still accepted.
	tokA2 := signGameTokenWithKID(t, privA, "key-a", gameClaims("player-a"))
	_, err = authenticator.Authenticate(t.Context(), requestWithBearer(t, tokA2))
	requireUnauthenticated(t, err)
}

// TestArgusAuthenticatorPeriodicRefreshRetiresKeys verifies the background refresh goroutine
// (not just the on-demand unknown-kid re-fetch) replaces the local key set, so a retired key
// stops being trusted even when no token with the new key ID arrives. A short refresh interval
// keeps the test fast.
func TestArgusAuthenticatorPeriodicRefreshRetiresKeys(t *testing.T) {
	pubA, privA, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pubB, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	keyA := ed25519JWK("key-a", pubA)
	keyB := ed25519JWK("key-b", pubB)

	server := newMutableJWKSServer(t, keyA)
	authenticator, err := newArgusAuthenticator(server.URL, "argus/example", zerolog.Nop(), refreshOptions{
		refreshInterval:        50 * time.Millisecond,
		refreshUnknownKIDEvery: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(authenticator.Close)

	tokA := signGameTokenWithKID(t, privA, "key-a", gameClaims("player-a"))
	player, err := authenticator.Authenticate(t.Context(), requestWithBearer(t, tokA))
	require.NoError(t, err)
	require.Equal(t, world.PlayerIdentity("player-a"), player)

	// Retire key-a and publish key-b only, then wait for the periodic refresh to replace the
	// local key set. Before the fix there was no refresh goroutine, so key-a was trusted forever.
	server.setKeys(keyB)
	require.Eventually(t, func() bool {
		_, authErr := authenticator.Authenticate(t.Context(), requestWithBearer(t, tokA))
		return authErr != nil
	}, 2*time.Second, 20*time.Millisecond, "key-a should be rejected after the background refresh retires it")
	_, err = authenticator.Authenticate(t.Context(), requestWithBearer(t, tokA))
	requireUnauthenticated(t, err)
}

func TestRepeatedPlayerRequestsFollowKeyReplacement(t *testing.T) {
	t.Parallel()

	first, oldSigner, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	second, newSigner, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	server := newMutableJWKSServer(t, ed25519JWK("test-key", first))
	auth, err := newArgusAuthenticator(server.URL, "argus/example", zerolog.Nop(), refreshOptions{
		refreshInterval: 50 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(auth.Close)

	claims := gameClaims("player")
	oldRequest := requestWithBearer(t, signGameToken(t, oldSigner, claims))
	newRequest := requestWithBearer(t, signGameToken(t, newSigner, claims))

	for range 2 {
		_, err = auth.Authenticate(t.Context(), oldRequest)
		require.NoError(t, err)
		_, err = auth.Authenticate(t.Context(), newRequest)
		requireInvalidToken(t, err)
	}

	// Same key ID, same player and claims. Only the public key changed.
	server.setKeys(ed25519JWK("test-key", second))
	require.Eventually(t, func() bool {
		_, authErr := auth.Authenticate(t.Context(), newRequest)
		return authErr == nil
	}, 2*time.Second, 20*time.Millisecond)

	_, err = auth.Authenticate(t.Context(), oldRequest)
	requireInvalidToken(t, err)
}

func TestRepeatedPlayerRequestsCheckExpiration(t *testing.T) {
	t.Parallel()

	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	auth := startArgus(t, newAuthTestServer(t, public).URL)

	synctest.Test(t, func(t *testing.T) {
		claims := gameClaims("player")
		claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(2 * time.Second))
		req := requestWithBearer(t, signGameToken(t, private, claims))

		for range 2 {
			_, err := auth.Authenticate(t.Context(), req)
			require.NoError(t, err)
		}

		time.Sleep(time.Until(claims.ExpiresAt.Time))

		_, err := auth.Authenticate(t.Context(), req)
		requireInvalidToken(t, err)
	})
}

// The caller learns only that its token is invalid; the shard's log says why.
func TestArgusAuthenticatorLogsWhyItRefusedAToken(t *testing.T) {
	t.Parallel()

	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	server := newAuthTestServer(t, publicKey)

	var logged bytes.Buffer

	authenticator, err := NewArgusAuthenticator(server.URL, "argus/example", zerolog.New(&logged))
	require.NoError(t, err)
	t.Cleanup(authenticator.Close)

	claims := gameClaims("player-123")
	claims.Audience = jwt.ClaimStrings{"argus/other"}
	_, err = authenticator.Authenticate(t.Context(), requestWithBearer(t, signGameToken(t, privateKey, claims)))
	requireInvalidToken(t, err)
	require.Contains(t, logged.String(), "token has invalid audience")
}

// A token whose key ID the JWKS does not publish spends an on-demand refresh. Under keyfunc's
// default of one such refresh every five minutes, that made the shard refuse, as unauthenticated,
// the next valid token signed by a key Argus Auth had published since, and a client that is
// refused so does not come back.
func TestArgusAuthenticatorUnknownKeyDoesNotLockOutRotatedKey(t *testing.T) {
	t.Parallel()

	pubA, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, junk, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	keyA, keyB := ed25519JWK("key-a", pubA), ed25519JWK("key-b", pubB)
	server := newMutableJWKSServer(t, keyA)
	authenticator := startArgus(t, server.URL)

	// The refresh this token sets off finds no such key, so it is refused for good.
	_, err = authenticator.Authenticate(t.Context(),
		requestWithBearer(t, signGameTokenWithKID(t, junk, "junk-kid", gameClaims("mallory"))))
	requireUnauthenticated(t, err)

	server.setKeys(keyA, keyB)
	requireEventuallyAccepted(t, authenticator, signGameTokenWithKID(t, privB, "key-b", gameClaims("player-b")),
		"player-b", keyWait+time.Second)
}

// However fast one caller sends tokens with unknown key IDs, the shard fetches the JWKS at most
// once per unknownKIDRefreshEvery, and the first fetch after a rotation teaches it the new key for
// everybody: a valid token is accepted soon after, and is never refused as unauthenticated.
func TestArgusAuthenticatorUnknownKeyFloodCannotStarveRotation(t *testing.T) {
	t.Parallel()

	pubA, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, junk, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	keyA, keyB := ed25519JWK("key-a", pubA), ed25519JWK("key-b", pubB)
	server := newMutableJWKSServer(t, keyA)
	authenticator := startArgus(t, server.URL)
	before := server.fetches.Load()

	const floodFor, flooders = 4 * time.Second, 4

	junkTokens := make([]string, flooders)
	for f := range junkTokens {
		junkTokens[f] = signGameTokenWithKID(t, junk, fmt.Sprintf("junk-%d", f), gameClaims("mallory"))
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		odd  []error
		sent int
	)

	start := time.Now()
	flood, stop := context.WithTimeout(t.Context(), floodFor)

	defer stop()

	for _, token := range junkTokens {
		wg.Go(func() {
			for flood.Err() == nil {
				_, authErr := authenticator.Authenticate(t.Context(), requestWithBearer(t, token))
				code := connect.CodeOf(authErr)

				mu.Lock()

				sent++

				if code != connect.CodeUnauthenticated && code != connect.CodeUnavailable {
					odd = append(odd, authErr)
				}
				mu.Unlock()
				time.Sleep(time.Millisecond)
			}
		})
	}

	t.Cleanup(wg.Wait)

	// Rotate while the flood takes every fetch it can get.
	time.Sleep(floodFor / 4)
	server.setKeys(keyA, keyB)
	requireEventuallyAccepted(t, authenticator, signGameTokenWithKID(t, privB, "key-b", gameClaims("player-b")),
		"player-b", 2*unknownKIDRefreshEvery+keyWait+time.Second)

	wg.Wait()

	elapsed := time.Since(start)

	require.Empty(t, odd, "a token with an unknown key ID is refused or put off, nothing else")

	// The first fetch is at once, and each later one an interval after the one before.
	limit := 1 + int64(elapsed/unknownKIDRefreshEvery)
	fetched := server.fetches.Load() - before
	t.Logf("%d tokens with unknown key IDs made %d JWKS fetches in %v", sent, fetched, elapsed.Round(time.Millisecond))
	require.LessOrEqual(t, fetched, limit, "JWKS fetches set off by %d tokens", sent)
}

// When the JWKS cannot be fetched, a token signed by a key the shard has not seen is neither
// accepted nor refused: the shard is unavailable, and the client comes back. Tokens signed by
// keys it holds are still accepted.
func TestArgusAuthenticatorUnreachableJWKSIsUnavailable(t *testing.T) {
	t.Parallel()

	pubA, privA, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	keyA, keyB := ed25519JWK("key-a", pubA), ed25519JWK("key-b", pubB)
	server := newMutableJWKSServer(t, keyA)
	authenticator := startArgus(t, server.URL)

	server.setKeys(keyA, keyB)
	server.down.Store(true)

	tokB := signGameTokenWithKID(t, privB, "key-b", gameClaims("player-b"))
	_, err = authenticator.Authenticate(t.Context(), requestWithBearer(t, tokB))
	require.Error(t, err)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "error: %v", err)

	player, err := authenticator.Authenticate(t.Context(),
		requestWithBearer(t, signGameTokenWithKID(t, privA, "key-a", gameClaims("player-a"))))
	require.NoError(t, err)
	require.Equal(t, world.PlayerIdentity("player-a"), player)

	server.down.Store(false)
	requireEventuallyAccepted(t, authenticator, tokB, "player-b", keyWait+time.Second)
}

// TestNewArgusAuthenticatorFailsFastWhenJWKSUnreachable ensures the refresh-capable constructor
// still fails at startup when the JWKS cannot be fetched, instead of silently starting with an
// empty key set (keyfunc.NewDefault does not return this error by default).
func TestNewArgusAuthenticatorFailsFastWhenJWKSUnreachable(t *testing.T) {
	t.Run("non-200 response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "down", http.StatusInternalServerError)
		}))
		t.Cleanup(server.Close)

		_, err := NewArgusAuthenticator(server.URL, "argus/example", zerolog.Nop())
		require.Error(t, err)
		require.ErrorContains(t, err, "failed to create keyfunc")
	})

	t.Run("connection refused", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"keys":[]}`))
		}))
		server.Close() // Stop the server so the JWKS fetch is unreachable.

		_, err := NewArgusAuthenticator(server.URL, "argus/example", zerolog.Nop())
		require.Error(t, err)
		require.ErrorContains(t, err, "failed to create keyfunc")
	})
}

func TestAuthenticatorDevUsesPlayerID(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Player-Id", " player-123 ")

	player, err := DevAuthenticator{}.Authenticate(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, world.PlayerIdentity("player-123"), player)

	_, err = DevAuthenticator{}.Authenticate(t.Context(), httptest.NewRequest(http.MethodGet, "/", nil))
	requireUnauthenticated(t, err)
}

func requireUnauthenticated(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "error: %v", err)
}

// startArgus starts an authenticator with the production refresh settings against the JWKS at
// url, for the game "argus/example".
func startArgus(t *testing.T, url string) *ArgusAuthenticator {
	t.Helper()

	authenticator, err := NewArgusAuthenticator(url, "argus/example", zerolog.Nop())
	require.NoError(t, err)
	t.Cleanup(authenticator.Close)

	return authenticator
}

// requireInvalidToken requires the refusal of a bearer token, which tells the caller nothing more.
func requireInvalidToken(t *testing.T, err error) {
	t.Helper()
	requireUnauthenticated(t, err)

	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	require.Equal(t, "invalid token", connectErr.Message())
}

// requireEventuallyAccepted authenticates token the way a client that is told the shard is
// unavailable comes back, until it is accepted as subject. No answer may be another refusal.
func requireEventuallyAccepted(t *testing.T, a Authenticator, token, subject string, within time.Duration) {
	t.Helper()

	start := time.Now()

	for attempt := 1; ; attempt++ {
		player, err := a.Authenticate(t.Context(), requestWithBearer(t, token))
		if err == nil {
			require.Equal(t, world.PlayerIdentity(subject), player)
			t.Logf("accepted on attempt %d after %v", attempt, time.Since(start).Round(time.Millisecond))

			return
		}

		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "attempt %d: %v", attempt, err)
		require.Less(t, time.Since(start), within, "attempt %d: still unavailable: %v", attempt, err)
		time.Sleep(100 * time.Millisecond)
	}
}

// newAuthTestServer serves a JWKS with publicKey as "test-key", followed by extraKeys.
func newAuthTestServer(tb testing.TB, publicKey ed25519.PublicKey, extraKeys ...map[string]string) *httptest.Server {
	tb.Helper()

	keys := append([]map[string]string{{
		"kty": "OKP",
		"crv": "Ed25519",
		"alg": "EdDSA",
		"use": "sig",
		"kid": "test-key",
		"x":   base64.RawURLEncoding.EncodeToString(publicKey),
	}}, extraKeys...)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/auth/jwks" {
			http.NotFound(w, req)
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	tb.Cleanup(server.Close)

	return server
}

func signGameToken(tb testing.TB, privateKey ed25519.PrivateKey, claims jwt.RegisteredClaims) string {
	tb.Helper()
	return signGameTokenWithKID(tb, privateKey, "test-key", claims)
}

func signGameTokenWithKID(
	tb testing.TB, privateKey ed25519.PrivateKey, kid string, claims jwt.RegisteredClaims,
) string {
	tb.Helper()

	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["kid"] = kid
	signed, err := token.SignedString(privateKey)
	require.NoError(tb, err)

	return signed
}

func requestWithBearer(tb testing.TB, token string) *http.Request {
	tb.Helper()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	return req
}

// gameClaims builds a valid Argus Auth game-token claim set for the given subject. The audience is
// the fixed game ID used by these tests.
func gameClaims(subject string) jwt.RegisteredClaims {
	return jwt.RegisteredClaims{
		Subject:   subject,
		Audience:  jwt.ClaimStrings{"argus/example"},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}
}

// ed25519JWK returns the public JWK JSON object for an Ed25519 key with the given kid.
func ed25519JWK(kid string, publicKey ed25519.PublicKey) map[string]string {
	return map[string]string{
		"kty": "OKP",
		"crv": "Ed25519",
		"alg": "EdDSA",
		"use": "sig",
		"kid": kid,
		"x":   base64.RawURLEncoding.EncodeToString(publicKey),
	}
}

// mutableJWKSServer is an httptest JWKS endpoint whose served keys can be rotated at runtime,
// so tests can simulate Argus Auth adding or retiring a signing key after startup.
type mutableJWKSServer struct {
	*httptest.Server

	// fetches counts the requests for the JWKS; while down is set, they fail.
	fetches atomic.Int64
	down    atomic.Bool
	delay   atomic.Int64 // nanoseconds

	mu      sync.Mutex
	keys    []map[string]string
	onFetch func(req *http.Request)
}

func newMutableJWKSServer(t *testing.T, keys ...map[string]string) *mutableJWKSServer {
	t.Helper()

	server := &mutableJWKSServer{keys: keys}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		server.fetches.Add(1)

		server.mu.Lock()
		hook := server.onFetch
		snapshot := append([]map[string]string(nil), server.keys...)
		server.mu.Unlock()

		if hook != nil {
			hook(req)
		}

		if d := time.Duration(server.delay.Load()); d > 0 {
			time.Sleep(d)
		}

		if server.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"keys": snapshot})
	}))
	t.Cleanup(server.Close)

	return server
}

func (s *mutableJWKSServer) setOnFetch(fn func(req *http.Request)) {
	s.mu.Lock()
	s.onFetch = fn
	s.mu.Unlock()
}

func (s *mutableJWKSServer) setKeys(keys ...map[string]string) {
	s.mu.Lock()
	s.keys = keys
	s.mu.Unlock()
}

// A Subscribe client authenticates every Send against the same provider.
func BenchmarkArgusAuthenticate(b *testing.B) {
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(b, err)
	provider := newAuthTestServer(b, public)
	auth, err := NewArgusAuthenticator(provider.URL, "argus/example", zerolog.Nop())
	require.NoError(b, err)
	b.Cleanup(auth.Close)

	for _, players := range []int{1, 256, 1024} {
		b.Run(fmt.Sprintf("players=%d", players), func(b *testing.B) {
			requests := make([]*http.Request, players)
			for i := range requests {
				claims := gameClaims(fmt.Sprintf("player-%d", i))
				requests[i] = requestWithBearer(b, signGameToken(b, private, claims))
			}

			b.ReportAllocs()

			i := 0

			for b.Loop() {
				if _, err := auth.Authenticate(b.Context(), requests[i]); err != nil {
					b.Fatal(err)
				}

				i = (i + 1) % len(requests)
			}
		})
	}
}

func TestConcurrentPlayerAuthentication(t *testing.T) {
	t.Parallel()

	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	provider := newAuthTestServer(t, public)
	auth := startArgus(t, provider.URL+"/")

	for i := range 16 {
		subject := fmt.Sprintf("player-%d", i)
		t.Run(subject, func(t *testing.T) {
			t.Parallel()

			token := signGameToken(t, private, gameClaims(subject))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header = Bearer(token)

			for range 4 {
				id, authErr := auth.Authenticate(t.Context(), req)
				require.NoError(t, authErr)
				require.Equal(t, world.PlayerIdentity(subject), id)
			}
		})
	}
}

// TestArgusAuthenticatorCoalescesConcurrentRotationRefreshes: when many players arrive at once
// with a newly rotated key ID, they share one in-flight JWKS fetch and all succeed immediately
// rather than sleeping for unknownKIDRefreshEvery or failing with CodeUnavailable.
func TestArgusAuthenticatorCoalescesConcurrentRotationRefreshes(t *testing.T) {
	t.Parallel()

	pubA, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	keyA, keyB := ed25519JWK("key-a", pubA), ed25519JWK("key-b", pubB)
	server := newMutableJWKSServer(t, keyA)
	authenticator := startArgus(t, server.URL)

	before := server.fetches.Load()

	server.setKeys(keyA, keyB)
	server.delay.Store(int64(40 * time.Millisecond))

	const callers = 10

	tokens := make([]string, callers)
	for i := range tokens {
		tokens[i] = signGameTokenWithKID(t, privB, "key-b", gameClaims(fmt.Sprintf("player-%d", i)))
	}

	var (
		wg   sync.WaitGroup
		errs = make([]error, callers)
		ids  = make([]world.Identity, callers)
	)

	start := time.Now()
	ready := make(chan struct{})

	for i := range callers {
		wg.Go(func() {
			<-ready

			ids[i], errs[i] = authenticator.Authenticate(t.Context(), requestWithBearer(t, tokens[i]))
		})
	}

	close(ready)
	wg.Wait()

	elapsed := time.Since(start)

	for i := range callers {
		require.NoError(t, errs[i], "caller %d", i)
		require.Equal(t, world.PlayerIdentity(fmt.Sprintf("player-%d", i)), ids[i])
	}

	require.Equal(t, int64(1), server.fetches.Load()-before, "concurrent callers must share one JWKS fetch")
	require.Less(t, elapsed, unknownKIDRefreshEvery/2, "coalesced rotation must not wait out cooldown")
}

// TestArgusAuthenticatorStaleInFlightFetchNeverRefusesRotatedKey: if an unknown-KID fetch already
// snapshot the pre-rotation JWKS before Argus Auth rotated keys, a valid rotated-key caller that
// joined that in-flight fetch must never be refused as CodeUnauthenticated; it waits for a fresh
// post-arrival fetch (or gets CodeUnavailable if its own deadline expires first).
func TestArgusAuthenticatorStaleInFlightFetchNeverRefusesRotatedKey(t *testing.T) {
	t.Parallel()

	pubA, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, junk, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	keyA, keyB := ed25519JWK("key-a", pubA), ed25519JWK("key-b", pubB)
	server := newMutableJWKSServer(t, keyA)
	authenticator, err := newArgusAuthenticator(server.URL, "argus/example", zerolog.Nop(), refreshOptions{
		refreshUnknownKIDEvery: 80 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(authenticator.Close)

	// Hold the first on-demand fetch after it snapshots pre-rotation keys [keyA], rotate to
	// [keyA, keyB], then let a rotated key-b caller join that stale in-flight fetch.
	inFlight := make(chan struct{})
	release := make(chan struct{})

	var firstFetch atomic.Bool

	server.setOnFetch(func(_ *http.Request) {
		if firstFetch.CompareAndSwap(false, true) {
			close(inFlight)
			<-release
		}
	})

	junkReq := requestWithBearer(t, signGameTokenWithKID(t, junk, "junk-kid", gameClaims("mallory")))
	junkErr := make(chan error, 1)

	go func() {
		_, authErr := authenticator.Authenticate(t.Context(), junkReq)
		junkErr <- authErr
	}()

	<-inFlight

	// Argus Auth rotates keys while the leader's fetch already captured the pre-rotation JWKS.
	server.setKeys(keyA, keyB)

	type rotatedResult struct {
		id  world.Identity
		err error
	}

	rotatedReq := requestWithBearer(t, signGameTokenWithKID(t, privB, "key-b", gameClaims("player-b")))
	rotatedDone := make(chan rotatedResult, 1)

	go func() {
		id, authErr := authenticator.Authenticate(t.Context(), rotatedReq)
		rotatedDone <- rotatedResult{id: id, err: authErr}
	}()

	// Let player-b join the stale in-flight call, then release the stale pre-rotation response.
	time.Sleep(25 * time.Millisecond)
	close(release)

	requireUnauthenticated(t, <-junkErr)

	got := <-rotatedDone
	require.NoError(t, got.err, "follower on a stale pre-rotation fetch must retry, never return Unauthenticated")
	require.Equal(t, world.PlayerIdentity("player-b"), got.id)
}

// TestArgusAuthenticatorLeaderRespectsContextCancel: cancelling the leader's request context
// during a slow JWKS fetch returns promptly instead of blocking until jwksTimeout.
func TestArgusAuthenticatorLeaderRespectsContextCancel(t *testing.T) {
	t.Parallel()

	pubA, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, junk, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	server := newMutableJWKSServer(t, ed25519JWK("key-a", pubA))
	authenticator := startArgus(t, server.URL)

	inFlight := make(chan struct{})
	release := make(chan struct{})

	t.Cleanup(func() { close(release) })

	server.setOnFetch(func(req *http.Request) {
		select {
		case <-inFlight:
		default:
			close(inFlight)
		}

		select {
		case <-release:
		case <-req.Context().Done():
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	slowReq := requestWithBearer(t, signGameTokenWithKID(t, junk, "slow-kid", gameClaims("player-x")))
	done := make(chan error, 1)
	start := time.Now()

	go func() {
		_, authErr := authenticator.Authenticate(ctx, slowReq)
		done <- authErr
	}()

	<-inFlight
	cancel()

	authErr := <-done
	elapsed := time.Since(start)

	require.Error(t, authErr)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(authErr), "error: %v", authErr)
	require.Less(t, elapsed, jwksTimeout/2, "canceled leader must return promptly instead of waiting out jwksTimeout")
}

// TestArgusAuthenticatorUnknownKeyFloodShedsExcessCallers: a burst of concurrent unknown-KID
// tokens must shed excess callers immediately with CodeUnavailable instead of parking every
// caller across the refresh cooldown.
func TestArgusAuthenticatorUnknownKeyFloodShedsExcessCallers(t *testing.T) {
	t.Parallel()

	pubA, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, junk, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	server := newMutableJWKSServer(t, ed25519JWK("key-a", pubA))
	authenticator := startArgus(t, server.URL)
	before := server.fetches.Load()

	const callers = 200

	type result struct {
		code       connect.Code
		took       time.Duration
		finishedAt time.Time
	}

	results := make([]result, callers)
	ready := make(chan struct{})

	var wg sync.WaitGroup

	for i := range callers {
		token := signGameTokenWithKID(t, junk, fmt.Sprintf("junk-%d", i), gameClaims("mallory"))
		req := requestWithBearer(t, token)

		wg.Go(func() {
			<-ready

			at := time.Now()
			_, authErr := authenticator.Authenticate(t.Context(), req)
			done := time.Now()
			results[i] = result{code: connect.CodeOf(authErr), took: done.Sub(at), finishedAt: done}
		})
	}

	close(ready)
	wg.Wait()

	// Find when the first on-demand fetch completed (earliest unauthenticated caller). Callers
	// arriving while that fetch is in flight legitimately coalesce onto it before the cooldown
	// begins; measuring post-fetch wait isolates cooldown shedding from CPU-load jitter on the
	// shared HTTP fetch.
	var firstUnauthDone time.Time

	for _, r := range results {
		if r.code == connect.CodeUnauthenticated &&
			(firstUnauthDone.IsZero() || r.finishedAt.Before(firstUnauthDone)) {
			firstUnauthDone = r.finishedAt
		}
	}

	require.False(t, firstUnauthDone.IsZero(), "at least one caller must complete the initial fetch")

	var (
		unauth, unavail int
		held            time.Duration
		postFetchHeld   time.Duration
		unavailSlow     int
	)

	for _, r := range results {
		held += r.took

		postFetch := max(0, r.finishedAt.Sub(firstUnauthDone))
		postFetchHeld += postFetch

		if r.code == connect.CodeUnauthenticated {
			unauth++

			continue
		}

		require.Equal(t, connect.CodeUnavailable, r.code, "unexpected connect code")

		unavail++

		if postFetch >= unknownKIDRefreshEvery/2 {
			unavailSlow++
		}
	}

	fetches := server.fetches.Load() - before
	t.Logf("unauth=%d unavail=%d slow_unavail=%d fetches=%d held=%v post_fetch_held=%v",
		unauth, unavail, unavailSlow, fetches, held.Round(time.Millisecond), postFetchHeld.Round(time.Millisecond))

	require.LessOrEqual(t, fetches, int64(2), "burst must stay paced by unknownKIDRefreshEvery")
	require.GreaterOrEqual(t, unavail, callers-2, "excess unknown-KID callers must be shed as unavailable")
	require.Zero(t, unavailSlow,
		"shed callers must return promptly after the initial fetch instead of parking across cooldown")
	require.Less(t, postFetchHeld, 10*time.Second,
		"total caller goroutine-time held after the initial fetch must stay near one cooldown wait")
}

// TestArgusAuthenticatorSlowFetchShedsExcessInFlightCallers verifies that when a JWKS fetch is
// slow, callers arriving beyond maxInFlightWaiters are shed immediately with CodeUnavailable
// instead of all parking until the fetch or keyWait finishes.
func TestArgusAuthenticatorSlowFetchShedsExcessInFlightCallers(t *testing.T) {
	t.Parallel()

	pubA, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, junk, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	server := newMutableJWKSServer(t, ed25519JWK("key-a", pubA))
	authenticator := startArgus(t, server.URL)

	const fetchDelay = 400 * time.Millisecond

	server.delay.Store(int64(fetchDelay))

	const callers = 100

	type result struct {
		code connect.Code
		took time.Duration
	}

	results := make([]result, callers)
	ready := make(chan struct{})

	var wg sync.WaitGroup

	for i := range callers {
		token := signGameTokenWithKID(t, junk, fmt.Sprintf("slow-junk-%d", i), gameClaims("mallory"))
		req := requestWithBearer(t, token)

		wg.Go(func() {
			<-ready

			at := time.Now()
			_, authErr := authenticator.Authenticate(t.Context(), req)
			results[i] = result{code: connect.CodeOf(authErr), took: time.Since(at)}
		})
	}

	close(ready)
	wg.Wait()

	var fastShed int

	for _, r := range results {
		if r.code == connect.CodeUnavailable && r.took < fetchDelay/2 {
			fastShed++
		}
	}

	require.GreaterOrEqual(t, fastShed, callers-(maxInFlightWaiters+2),
		"excess callers arriving during a slow in-flight fetch must be shed immediately")
}
