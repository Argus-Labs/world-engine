<div align="center"> <!-- markdownlint-disable-line first-line-heading -->
  <img alt="World Engine" src="https://i.imgur.com/P6YpZCT.png" width=250 />
  <br/>
  Build multiplayer games in Go with a lean tick-loop runtime, binary WebSocket MessagePack sync, and zero-dependency TypeScript and C#/Unity clients.
</div>

## Slim v4 Architecture

World Engine Slim v4 centers on five minimal building blocks:

1. **Plain Go private state + thin keyed sync layer (`world`)** — keep private game state in plain Go structs, slices, maps, or paged insertion-ordered `world.Map[K, V]`; replicate client-visible state with `world.SyncMap[K, V]`, `world.SyncVar[T]`, `world.SyncPlayer[T]`, `world.Command[T]`, `world.Input[T]`, and `world.Event[T]`. Optional `world/bag` (entity cascade destroy) and `world/physics` (Box2D integration) sit cleanly outside core.
2. **Boot-compiled MessagePack wire codec (`world/msgpack`)** — positional struct arrays with FNV-1a-32 wire-name type IDs, tolerant forward/backward decoding, strict untrusted-input bounds + 64-depth checks, append-only `schema.json`, and zero `protoc`/`buf`/`wire.gen.go`/`world.lock` ceremony.
3. **Single binary WebSocket transport (`world/sync`, `world/session`)** — first-message `ClientHello`/`ServerHello` bidirectional schema compatibility, zero-copy shared tick broadcast, `DeflateRaw` baseline compression, per-tick `orderIdx` event merge, and 1-to-1 close codes `4001`–`4008`.
4. **Batteries-included shard host (`world/server`)** — public `--addr` (`/ws`, `/livez`, `/readyz`), admin `--admin-addr` (`/debug/info`, `/debug/state`, `/debug/command`, `/schema`, `/metrics`), `--dump-schema`, typed `HostLink`, and opt-in whole-state snapshots (`world/snapshot`).
5. **Zero-dependency client SDKs (`sdk/typescript`, `sdk/csharp`, `sdk/unity`)** — self-contained MessagePack readers/writers, WebSocket + raw DEFLATE, plus prediction, fixed-step clocks, motion interpolation, and Three.js / Unity helpers.

## Quick start

```sh
# Generate schema.json and client bindings from a shard binary
go run ./cli/cmd/world gen --pkg ./templates/basic/server --schema templates/basic/server/schema.json

# Watch, rebuild, run in --dev mode, and auto-regenerate client bindings on save
go run ./cli/cmd/world dev --pkg ./templates/basic/server --dir ./templates/basic

# Inspect a running shard via its admin HTTP/JSON API
go run ./cli/cmd/world debug info
go run ./cli/cmd/world debug state
go run ./cli/cmd/world debug command game.CreatePlayer '{"Nickname":"alice"}'
```

## Repository map

| Area | Path |
| --- | --- |
| Core runtime, msgpack, sync, session, server, gen | [world/](world/) |
| Optional entity bag & Box2D physics wrapper | [world/bag/](world/bag/), [world/physics/](world/physics/) |
| Standalone libraries (Box2D, immutable collections) | [pkg/box2d/](pkg/box2d/), [pkg/immutable/](pkg/immutable/) |
| Slim CLI (`gen`, `dev`, `debug`) | [cli/](cli/) |
| Zero-dependency client SDKs | [sdk/typescript/](sdk/typescript/), [sdk/csharp/](sdk/csharp/), [sdk/unity/](sdk/unity/) |
| Starter templates & playable examples | [templates/](templates/), [examples/](examples/) |
| Cross-runtime protocol conformance | [tests/conformance/](tests/conformance/) |

## Development

Install [proto](https://moonrepo.dev/docs/proto/install), then run `proto trust && proto install` from the repository root to install the pinned Go, moon, and golangci-lint versions in `.prototools`.

```sh
moon run world-engine:build        # Build Go packages
moon run world-engine:lint         # Lint with .golangci.yaml
moon run world-engine:test         # Run Go tests
moon run world-engine:test-race    # Run concurrency/race tests
moon run world-engine:world-allocs # Assert zero hot-path allocations
moon run cli:lint cli:test         # Lint and test the slim CLI
moon run sdk-typescript:test       # Build and test @argus-labs/world (0 runtime deps)
moon run sdk-csharp:test           # Build and test WorldEngine.World (0 NuGet deps)
moon run conformance:test          # Cross-runtime Go/TS/C# protocol conformance
moon run examples:check examples:build examples:test
```
