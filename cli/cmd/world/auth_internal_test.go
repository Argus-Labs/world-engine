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

	"connectrpc.com/connect"
	"github.com/goccy/go-json"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"

	"github.com/argus-labs/world-engine/cli/internal/shardclient"
)

// bearerAuth sends an Authorization: Bearer token header on Connect RPC calls.
type bearerAuth string

func (b bearerAuth) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set("Authorization", "Bearer "+string(b))

		return next(ctx, req)
	}
}

func (b bearerAuth) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set("Authorization", "Bearer "+string(b))

		return conn
	}
}

func (b bearerAuth) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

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

	shard := p.startShard(ctx, t, "WORLD_SNAPSHOT_DIR="+t.TempDir())
	client := shardclient.New(shard.url, shardclient.Management{URL: shard.management})

	desc, err := client.Describe(ctx)
	require.NoError(t, err)

	_, reply, err := client.SendCommand(
		ctx, desc, "lee", "CreatePlayer", []byte(`{"Nickname": "lee"}`),
		connect.WithInterceptors(bearerAuth(token)),
	)
	require.NoError(t, err)
	require.True(t, reply.OK(), "reply: %+v", reply)

	state, err := client.Debug.GetState(ctx, connect.NewRequest(&worldv3.GetStateRequest{
		Types: []string{"game.PlayerTag"},
	}))
	require.NoError(t, err)

	owners := make(map[uint64]string, len(state.Msg.GetEntities()))
	for _, entity := range state.Msg.GetEntities() {
		owners[entity.GetId()] = entity.GetOwner()
	}

	var leeOwner string

	for _, table := range state.Msg.GetTables() {
		if table.GetName() != "game.PlayerTag" {
			continue
		}

		for _, row := range table.GetRows() {
			var tag struct {
				Nickname string `json:"Nickname"`
			}
			require.NoError(t, json.Unmarshal([]byte(row.GetJson()), &tag))

			if tag.Nickname == "lee" {
				leeOwner = owners[row.GetEntity()]
			}
		}
	}

	require.Equal(t, "p:lee", leeOwner)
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
