# Playable World Engine examples

Each game directory is a World project. Its `world.toml` points to the Go server and
the generated files each client imports. The games use the [TypeScript SDK](../sdk/typescript)
and the [Unity package](../sdk/unity) from this checkout.

| Project | Game | Server | Clients |
| --- | --- | --- | --- |
| [Wake Relay](wake/world.toml) | Sail through eight drifting beacons with one to four players. | [Go](wake/server/game/game.go) | [Three.js](wake/client/threejs/main.ts) |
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

All launchers run `world dev --ephemeral --json` and wait for the first successful tick.
The CLI cleans up the temporary snapshots when the game stops. To use an existing shard, set
`WORLD_URL` to its address. For example, run `world dev` in `arcade/` and
`WORLD_URL=http://127.0.0.1:5000 npm run arcade` in this folder.

## Try prediction in Wake Relay

From `examples/`, run `npm run wake` after setup. Choose **Set sail** in
two tabs to share one 90-second round. Steer with WASD, the arrow keys, or
by holding a pointer on the water. Hold Space or the Boost button to spend
charge. A pickup refills the boat's charge and advances the whole crew.
Any player can start the next round.

Press N or click the connection indicator. Compare the predicted and
server positions while turning, then release the controls. Both positions
should agree once the boat stops and the unconfirmed count reaches zero.
Try adding delay in milliseconds to any example:

```sh
WORLD_UPLOAD_MS=65 WORLD_DOWNLOAD_MS=45 WORLD_JITTER_MS=21 npm run wake
```

The [controller](wake/client/threejs/pilot.ts) predicts the [server's movement
rule](wake/server/game/boat.go) and sends a batch of unconfirmed steps. The
[shard](wake/server/game/game.go) advances the owner's input cursor, checks
the beacon at the displayed tick and awards a single pickup. The
[scene](wake/client/threejs/stage.ts) renders the local prediction and
interpolates the other boats. The [two-client test](wake/live.test.ts)
interrupts the stream during a command and verifies recovery.

To inspect a live shard, run `world dev -C wake` from this directory and connect
with `WORLD_URL=http://127.0.0.1:5000 npm run wake`. The CLI prints a `world inspect`
command for the management listener, where `world inspect` and `world state` show the
shard's live tables and vars, and `world dev` keeps its snapshots under `wake/snapshots/`.

## Test a game rule

From the repository root, run `go test ./examples/...` with Go alone.
The [arcade test](arcade/server/game/game_test.go) switches games in one tick
while an input from the previous game is still pending. The
[arena test](arena/server/game/game_test.go) advances the clock to the exact
tick a disconnected player loses their seat.

Run `world check -C examples/wake` (or another game directory) to
also check generated clients, build the server and run its tests.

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
`world.toml` or `npm run gen` here to regenerate all projects. Commit the
updated lock, protocol, Go codecs and bindings together. Each game owns its
`client/threejs/generated/` directory. Arena also writes `client/unity/Generated/`.

From this folder, `npm run gen -- --check` checks for drift without writing,
`npm run build` type-checks and bundles all games, and `npm test` runs each
project's `live.test.ts` against a fresh Go shard. The launchers, streaming
proxy and network simulator live in [tools](tools/).
