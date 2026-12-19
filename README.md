<div align="center"> <!-- markdownlint-disable-line first-line-heading -->
  <img alt="World Engine" src="https://i.imgur.com/P6YpZCT.png" width=250 />
  <br/>
  Build multiplayer games in Go with a server that runs the simulation and generates typed clients.
  <br/>
  <br/>
  <a href="https://codecov.io/gh/Argus-Labs/world-engine" >
    <img alt="Code Coverage" src="https://codecov.io/gh/Argus-Labs/world-engine/branch/main/graph/badge.svg?token=XMH4P082HZ"/>
  </a>
  <a href="https://goreportcard.com/report/github.com/argus-labs/world-engine">
    <img src="https://goreportcard.com/badge/github.com/argus-labs/world-engine" alt="Go Report Card">
  </a>
  <a href="https://t.me/worldengine_dev" target="_blank">
    <img alt="Telegram Chat" src="https://img.shields.io/endpoint?color=neon&logo=telegram&label=chat&url=https%3A%2F%2Ftg.sumanjay.workers.dev%2Fworldengine_dev">
  </a>
  <a href="https://pkg.go.dev/github.com/argus-labs/world-engine/world" target="_blank">
    <img src="https://pkg.go.dev/badge/github.com/argus-labs/world-engine/world.svg" alt="Go Reference">
  </a>
  <a href="https://x.com/WorldEngineGG" target="_blank">
    <img alt="Twitter Follow" src="https://img.shields.io/twitter/follow/WorldEngineGG">
  </a>
</div>

## ⚠️ Work in Progress

The [quickstart](docs/quickstart.mdx) walks through a playable example. See
[games and state](docs/world/systems.mdx) for the Go API and
[clients](docs/world/clients.mdx) for Go, TypeScript, Three.js and Unity.
Follow the [release and recovery checklist](docs/world/operations.mdx) to test
a deployment. The framework is under active development and its APIs can change.

## Run your first game

From this checkout with Go 1.27.4 and Git, create a game in a new sibling
directory. The project pins its own CLI and uses this checkout of World Engine.

```sh
go run ./cli/cmd/world setup ../my-game --client typescript
cd ../my-game
go tool world dev --watch
```

After `Ready`, run `go tool world inspect` in a second terminal
inside the game. Edit a Go file to regenerate bindings and start a fresh
playtest. Run your graphical client separately. Use `--client csharp` or
`--client typescript,csharp` for other bindings, or omit it for a server-only game.

Run `go tool world check` to verify the project. Start `go tool world dev`
to keep snapshots on disk across restarts.

## Repository map

| To work on | Start here |
| --- | --- |
| A game | [Examples](examples/README.md) or a [starter](templates/) |
| Go runtime and simulation | [World](world/) |
| Client SDKs | [TypeScript and Three.js](sdk/typescript/), [C#](sdk/csharp/), [Unity](sdk/unity/) |
| Project tools | [CLI](cli/README.md) |
| Protocol and compatibility | [Protocol](proto/), [conformance](tests/conformance/), [Unity player tests](tests/unity/) |

Go consumers moving from `pkg/world` should follow the [import migration](tools/migrate-world/README.md).
Keep helpers with the code that uses them. Use `internal/` and `cli/internal/` when Go
should restrict imports across the repository or CLI boundary. Keep local fixtures in
`testdata/` and shared test games in [tests/fixtures](tests/fixtures/).
The standalone [Box2D](pkg/box2d/) and [immutable](pkg/immutable/) libraries keep their import paths.

## Go packages

Start with [world](world) for games, stores and ticks. Use
[worldtest](world/worldtest) to run the same game under a manual clock.

| Task | Package under `world` |
| --- | --- |
| Configure or embed a game server | [server](world/server) |
| Connect players and handle session events | [session](world/session) |
| Apply client state updates | [sync](world/sync) |
| Send messages between shards | [intershard](world/intershard) |
| Simulate 2D bodies and collisions | [physics](world/physics) |
| Persist and restore snapshots | [snapshot](world/snapshot) |
| Read wire schemas and codecs | [wire](world/wire) |
| Generate schemas and client code | [wiregen](world/wiregen) |

## Development

Install [proto](https://moonrepo.dev/docs/proto/install), then run `proto trust && proto install`
from the repository root to install the Go, moon and golangci-lint versions in `.prototools`
(`trust` lets proto load the golangci-lint plugin).
Keep proto's shims on your `PATH` so `go` and `moon` use those versions.

```sh
moon tasks                          # List project tasks
moon run world-engine:build          # Build Go packages
moon run world-engine:lint           # Lint with the pinned linter
moon run world-engine:lint-fix       # Apply lint fixes
moon run world-engine:test           # Run runtime and library tests
moon run world-engine:test-ci        # Write coverage.out and junit.xml
moon run world-engine:test-race      # Check multiplayer concurrency
moon run world-engine:world-fuzz     # Fuzz wire, sync privacy and intershard envelopes
moon run world-engine:test-soak      # Run a live shard under churn for 15 minutes
TEST_SEED=123 moon run world-engine:test  # Replay a test seed
```

gotestsum runs through `go tool`. Failing randomized tests log a seed for reproduction.
Moon's test tasks bypass its cache. Go's compilation and test caches remain enabled.

The Go suite replays fuzz seeds, including regression cases in `testdata/fuzz`.
Active fuzzing is opt-in with `moon run world-engine:world-fuzz`.

The soak test checks final client state, goroutines, memory after garbage
collection and reconnect behavior. To run longer, set `WORLD_SOAK_DURATION=1h`
and `WORLD_SOAK_TIMEOUT=90m`. Set `WORLD_SOAK_PROFILES` to a directory to
save heap and goroutine profiles for comparison. The workload uses a small
test game with accelerated ticks. Load-test your own game at its target tick rate.

The [playable examples](examples/README.md) each keep their Go server, clients
and generated bindings together. With Node 24 and Go installed, run
`cd examples && npm run setup` once. Then run `npm run arcade` for Sunskip
and Night Bloom, `npm run arena` to race another browser or Unity player, or
`npm run wake` to sail a co-op course with up to four browsers. Press N
in Wake Relay to compare predicted movement with server updates.

Run `moon run examples:check examples:build examples:test` to check the generated
bindings, build the browser games and play against temporary shards. Run
`moon run conformance:test` to compare the shared protocol fixtures. SDK tasks live
under `sdk-typescript`, `sdk-csharp` and `sdk-unity`. With Unity 6 installed,
set `UNITY_EDITOR` to the editor executable, run `moon run unity-tests:build`, then
`WORLD_UNITY_PLAYER="$PWD/tests/unity/Build/world-sample" moon run sdk-csharp:test`.

The transport bindings have separate projects.

- `moon run world-engine:proto-gen` regenerates the Go, TypeScript and C# clients from
  `proto/` using `buf.gen.yaml`. It needs Buf and the local `protoc-gen-go` and
  `protoc-gen-connect-go` (versions pinned in `.agents/setup`). The TypeScript and C#
  generators run remotely on buf.build, so it needs network access.
- `moon run proto-csharp:build` or `proto-csharp:pack` builds or packages the C#
  client. Requires the .NET SDK. Debug variants use `build-debug` and `pack-debug`.
- `moon run proto-ts:build` type-checks the TypeScript client, and
  `proto-ts:test` emits it as JavaScript and imports it in Node ESM. Both require
  Node/npm and a prior `npm install` in `proto/gen/ts`.

Moon replaces both Taskfiles. Task names use hyphens, for example `test:ci`
becomes `world-engine:test-ci`. C# `rebuild` cleans before building, and `update`
reports outdated dependencies without changing them. Formatting and analysis
failures propagate to the caller.

Go, client and determinism checks run on pull requests, pushes to `main` or
`release/**`, and tags. Feature branches get these checks through their pull requests.
Workflows select explicit Moon targets so cleanup and formatting never run automatically.

Box2D physics determinism requires the same build and CPU architecture. The World workflow runs
wire fixtures, fixed-point checks and the Box2D/physics suite on amd64 and arm64. Each runner
compares serial and parallel simulations locally. The Box2D workflow adds race and internal
assertion checks.

### Amp orbs

`.agents/setup` installs the pinned Go and moon versions, Buf and the local
protobuf generators, then downloads Go dependencies. It is safe to rerun and
keeps the tools available in new login shells. `.agents/resume` checks the Go
and moon versions without installing anything. Neither script requires secrets.

Go unit tests use in-process services; no database or background server is needed.
Docker-backed CLI integration tests, the .NET SDK, and TypeScript client npm
dependencies are optional and are not provisioned by orb setup.
