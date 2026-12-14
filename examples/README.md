# Playable World Engine examples

Each game directory is a World project. Its `world.toml` points to the Go server and
the generated files each client imports. The games use the [TypeScript SDK](../sdk/typescript)
and the [Unity package](../sdk/unity) from this checkout.

| Project | Game | Server | Clients |
| --- | --- | --- | --- |
| [Arcade](arcade/world.toml) | Sunskip and Night Bloom share one shard. Each player has their own glider or board. | [Go](arcade/server/game/game.go) | [Three.js](arcade/client/threejs/main.ts) |
| [Arena](arena/world.toml) | Two players race for the same prize in Gold Rush. | [Go](arena/server/game/game.go) | [Three.js](arena/client/threejs/main.ts) · [Unity](arena/client/unity/Arena.cs) |

## Run a game

With Go and Node 24 installed, run these commands from the repository root.

```sh
cd examples
npm run setup
npm run arcade
```

Setup installs the example dependencies and builds the local SDK. Run it once
after cloning or changing dependencies. After editing the SDK, rebuild it with
`npm --prefix ../sdk/typescript run build` from this folder.

For Gold Rush, run `npm run arena` and open the Vite URL in two tabs.
To use Unity as the second player, follow the [arena setup](../docs/world/clients.mdx#shared-arena).
Enable IMGUI, Physics and the legacy Input Manager or Both. Copy the
[whole Unity folder](arena/client/unity) into Assets, including `Generated/`.
Try restarting the shard with both players connected. Each client waits for
its own seat before accepting movement again.

Both launchers run `world dev --ephemeral --json` and wait for the first successful tick.
The CLI cleans up the temporary journal when the game stops. To use an existing one, set
`WORLD_URL` to its address. For example, run `world dev` in `arcade/` and
`WORLD_URL=http://127.0.0.1:5000 npm run arcade` in this folder.

## Test a game rule

From the repository root, run `go test ./examples/...` with Go alone.
The [arcade test](arcade/server/game/game_test.go) switches games in one tick
while an input from the previous game is still pending. The
[arena test](arena/server/game/game_test.go) advances the clock to the exact
tick a disconnected player loses their seat.

Run `world check -C examples/arena` or `world check -C examples/arcade` to
also check generated clients, build the server and enforce determinism.

## Measure Arcade under load

After setup, run this from `examples/`.

```sh
npm run load:arcade -- --players 64 --seconds 60
```

The default is 32 players for 30 seconds. The command always starts an isolated
shard and ignores `WORLD_URL`. All players join together. Each tries five
commands per second, alternating between solving Night Bloom and steering in
Sunskip. A rejected command, disconnect or incorrect game state fails the run.

The JSON result includes time to join all players, completed commands,
missed input slots and latency in milliseconds. Latency ends when the SDK
applies the reply. A client waits for its previous command and skips late
slots instead of sending a burst. Read `missed` alongside the percentiles.
For a staging run, import [loadArcade](arcade/load.ts) and supply a connection
factory with the staging address and a distinct test player per index.

## Add a browser game

Create a project alongside `arcade/` with a `world.toml`, one Go shard and
`client/threejs/index.html`. Set `[clients].typescript` to `"client/threejs/generated"`.
Run `npm run gen` here, then `npm run dev -- <directory>`. The launcher uses
`world dev` for the project's shard settings. Set `WORLD_URL` to use a separate
server. The build discovers every Three.js entry point automatically.

## Change the game

Edit the Go types in the game's `server/game/`. Run `world gen` beside its
`world.toml` or `npm run gen` here to regenerate both projects. Commit the
updated lock, protocol, Go codecs and bindings together. Each game owns its
`client/threejs/generated/` directory. Arena also writes `client/unity/Generated/`.

From this folder, `npm run gen -- --check` checks for drift without writing,
`npm run build` type-checks and bundles both games, and `npm test` runs each
project's `live.test.ts` against a fresh Go shard. The launchers, streaming
proxy and network simulator live in [tools](tools/).
