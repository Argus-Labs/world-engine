//go:build !windows

package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/game"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/replica"
	"github.com/argus-labs/world-engine/pkg/world/session"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// A project with Argus enabled must deliver the signed-in player to game code
// without any auth setup in the game or the shell.
func TestDevSignsInWithProjectAuth(t *testing.T) {
	p := scaffoldBasic(t)
	root, token := testGameLogin(t)

	config := filepath.Join(p.dir, "world.toml")
	settings := readFile(t, config) + "\n[auth]\nmode = \"argus\"\nurl = \"" + root + "/\"\n"
	require.NoError(t, os.WriteFile(config, []byte(settings), 0o600))

	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	shard := p.startShard(ctx, t, "game", "WORLD_JOURNAL_DIR="+t.TempDir())
	w, err := world.New(game.Definition())
	require.NoError(t, err)
	catalog, err := game.WireCatalog(w.Schema())
	require.NoError(t, err)

	mirror := replica.NewMirror(catalog)

	httpClient, closeIdle := session.NewH2CClient()
	defer closeIdle()

	streamCtx, end := context.WithTimeout(ctx, 10*time.Second)
	defer end()

	stream, err := session.NewClient(httpClient, shard.url).Open(streamCtx, mirror.Hello(), session.Bearer(token))
	require.NoError(t, err)

	receive := func() {
		t.Helper()

		msg, receiveErr := stream.Receive()
		require.NoError(t, receiveErr)
		require.NoError(t, mirror.Apply(msg))
	}
	for !mirror.Ready() {
		receive()
	}

	entry, ok := catalog.ByName("game.AttackPlayer")
	require.True(t, ok)

	attack, err := wire.CodecFor[game.AttackPlayer](catalog)
	require.NoError(t, err)

	cmd := game.AttackPlayer{Target: game.DefaultPlayerName(0), Damage: game.MaxHP}
	require.NoError(t, stream.Send(1, entry.ID, attack.Append(nil, &cmd)))

	for len(mirror.Replies()) == 0 {
		receive()
	}

	require.True(t, mirror.Replies()[0].OK())
	require.Equal(t, []game.PlayerDeath{{Nickname: cmd.Target, Killer: world.PlayerIdentity("lee")}},
		replica.EventsOf[game.PlayerDeath](mirror))
	require.NoError(t, stream.Close())
	shard.stop(ctx, t)
}

// testGameLogin provides a local signing-key endpoint and a short-lived game token.
func testGameLogin(t *testing.T) (string, string) {
	t.Helper()

	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /service/auth/jwks", func(w http.ResponseWriter, _ *http.Request) {
		key := map[string]string{
			"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig",
			"kid": "test", "x": base64.RawURLEncoding.EncodeToString(public),
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{key}})
	})
	provider := httptest.NewServer(mux)
	t.Cleanup(provider.Close)

	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.RegisteredClaims{
		Subject:   "lee",
		Audience:  jwt.ClaimStrings{"organization/mygame"},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(devLoopCommandTimeout)),
	})
	token.Header["kid"] = "test"
	signed, err := token.SignedString(private)
	require.NoError(t, err)

	return provider.URL + "/service", signed
}
