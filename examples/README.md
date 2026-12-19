# Playable World Engine Examples (Slim v4)

Each example pairs a Slim v4 Go shard (`server/`) with its checked-in `schema.json` and generated client bindings for the zero-dependency [TypeScript SDK](../sdk/typescript) and [C#/Unity SDK](../sdk/unity).

| Project | Game | Server | Clients |
| --- | --- | --- | --- |
| [Wake Relay](wake/server/game/game.go) | Sail through eight drifting beacons with up to four pilots, fixed-step prediction, and lag compensation. | [Go](wake/server/game/game.go) | [Three.js](wake/client/threejs/main.ts) |
| [Arcade](arcade/server/game/game.go) | Sunskip and Night Bloom share one shard using per-player `SyncPlayer` stores. | [Go](arcade/server/game/game.go) | [Three.js](arcade/client/threejs/main.ts) |
| [Arena](arena/server/game/game.go) | Two players race for the gold using `SyncMap`, `SyncPlayer`, and `SyncVar`. | [Go](arena/server/game/game.go) | [Three.js](arena/client/threejs/main.ts) · [Unity](arena/client/unity/Arena.cs) |

## Run a game

With Go and Node 24 installed:

```sh
cd examples
npm run setup
npm run arcade   # or: npm run arena | npm run wake
```

To add synthetic network delay/jitter:

```sh
WORLD_UPLOAD_MS=65 WORLD_DOWNLOAD_MS=45 WORLD_JITTER_MS=21 npm run wake
```

## Regenerate and test

```sh
cd examples
npm run gen             # Regenerate schema.json, game.gen.ts, and Game.g.cs
npm run gen -- --check  # Verify no schema or binding drift (CI)
npm run build           # Type-check and Vite-bundle all browser clients
npm test                # Run all live.test.ts suites against real Go shards over /ws
```
