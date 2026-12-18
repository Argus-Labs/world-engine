package wiregen_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
)

func TestTypeScript(t *testing.T) {
	t.Parallel()

	lock, err := wire.ParseLock(`version 3
epoch 1

public table game.Score = 1 {
  Points uint64 = 1
}

table game.ServerOnly = 2 {
  Internal array<99,sint8> = 1
}

command game.SetScore = 3 {
  Points uint64 = 1
  Ranks array<4,uint8> = 2
  Cells list<array<2,sint16>> = 3
  Keys map<uint16,bytes<8>> = 4
}

public var game.Clock = 4 {
  Tick uint64 = 1
}

input game.HostPing = 5 {
  At uint64 = 1
}

timers game.Alarm = 6 {
  Kind sint32 = 1
}

snapshotter game.Custom = 7 {
}
`)
	require.NoError(t, err)

	dir := t.TempDir()
	project := wiregen.ClientProject{GameID: "studio/arcade", ShardID: "match"}
	result := &wiregen.Result{Lock: lock}
	require.NoError(t, result.AddTypeScript(dir, "game", project))
	require.Len(t, result.Files, 1)
	assert.Equal(t, []string{filepath.Join(dir, "game.gen.ts")}, result.Stale())

	source := string(result.Files[0].Content)
	assert.Contains(t, source, `"Points": bigint`)
	assert.Contains(t, source, `s.table<Payloads["game.Score"]>(1, 1)`)
	assert.Contains(t, source, `s.singleton<Payloads["game.Clock"]>(4, 0)`)
	assert.Contains(t, source, `s.command<Payloads["game.SetScore"]>(3, 2)`)
	assert.Contains(t, source, `shardId: "match", gameId: "studio/arcade"`)
	assert.NotContains(t, source, "ServerOnly")
	assert.NotContains(t, source, "HostPing")
	assert.NotContains(t, source, "Alarm")
	assert.NotContains(t, source, "Custom")
	assert.NotContains(t, source, `"length":99`)
	assert.Contains(t, source, `"2":{"length":4,"bits":8}`)
	assert.Contains(t, source, `"game.SetScore.CellsItem":{"1":{"length":2,"bits":16}}`)
	assert.Contains(t, source, `"4":{"bytes":8,"keyBits":16}`)

	require.NoError(t, result.Write())
	require.Error(t, result.AddTypeScript(dir, "game", project))
	require.Len(t, result.Files, 1)

	result.Files = nil
	require.NoError(t, result.AddTypeScript(dir, "game", project))
	assert.Empty(t, result.Stale())
}

func TestTypeScriptEscapesProjectStringsAsJSON(t *testing.T) {
	t.Parallel()

	lock, err := wire.ParseLock("version 3\nepoch 1\n\npublic table game.Score = 1 {\n  Points uint64 = 1\n}\n")
	require.NoError(t, err)

	result := &wiregen.Result{Lock: lock}
	project := wiregen.ClientProject{
		ShardID: "s-\a-\v",
		GameID:  "studio/<😀>",
		AuthURL: "https://auth.example.com/login?a=1&b=2",
	}
	require.NoError(t, result.AddTypeScript(t.TempDir(), "game", project))

	src := string(result.Files[0].Content)
	assert.Contains(
		t,
		src,
		`shardId: "s-\u0007-\u000b", gameId: "studio/<😀>", authUrl: "https://auth.example.com/login?a=1&b=2"`,
	)
	assert.NotContains(t, src, `\a`)
	assert.NotContains(t, src, `\v`)
	assert.NotContains(t, src, `\U`)
	assert.NotContains(t, src, `\u0026`)
	assert.NotContains(t, src, `\u003c`)
	assert.NotContains(t, src, `\u003e`)
}
