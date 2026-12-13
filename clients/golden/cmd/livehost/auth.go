package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/goccy/go-json"
	"github.com/golang-jwt/jwt/v5"

	"github.com/argus-labs/world-engine/pkg/world/session"
)

// testLogin serves the sign-in contract on loopback for the SDK integration tests.
// Each browser handoff signs in a new test player. The real shard verifies the game token.
func (l *live) testLogin(lifetime time.Duration) (*httptest.Server, error) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, fmt.Errorf("generate test key: %w", err)
	}

	const gameID = "example/combat"

	var players atomic.Int64

	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/jwks", func(w http.ResponseWriter, _ *http.Request) {
		key := map[string]string{
			"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig",
			"kid": "test", "x": base64.RawURLEncoding.EncodeToString(public),
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{key}})
	})
	mux.HandleFunc("POST /auth/auth-handoff", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"handoffId":       strconv.FormatInt(players.Add(1), 10),
			"retrievalSecret": "test-proof", "browserUrl": "https://example.invalid/login",
		})
	})
	mux.HandleFunc("POST /auth/auth-handoff/status", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["retrievalSecret"] != "test-proof" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		_ = json.NewEncoder(w).
			Encode(map[string]string{"status": "success", "sessionToken": "player-" + body["handoffId"]})
	})
	mux.HandleFunc("POST /auth/game-token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string

		player, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !strings.HasPrefix(player, "player-") || json.NewDecoder(r.Body).Decode(&body) != nil ||
			body["gameId"] != gameID {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
			"aud": gameID, "sub": player, "exp": time.Now().Add(lifetime).Unix(),
		})
		token.Header["kid"] = "test"

		signed, signErr := token.SignedString(private)
		if signErr != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]string{"token": signed})
	})

	provider := httptest.NewServer(mux)
	l.opts.Authenticator = nil
	l.opts.AuthMode = session.AuthModeArgus
	l.opts.ArgusAuthURL, l.opts.ArgusAuthGameID = provider.URL, gameID

	return provider, nil
}
