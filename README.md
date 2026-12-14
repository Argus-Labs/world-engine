<div align="center"> <!-- markdownlint-disable-line first-line-heading -->
  <img alt="World Engine" src="https://i.imgur.com/P6YpZCT.png" width=250 />
  <br/>
  The world’s first Gamechain SDK that utilizes Argus Labs’ novel sharded rollup architecture.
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
  <a href="https://pkg.go.dev/github.com/argus-labs/world-engine/pkg/world" target="_blank">
    <img src="https://pkg.go.dev/badge/github.com/argus-labs/world-engine/pkg/world.svg" alt="Go Reference">
  </a>
  <a href="https://x.com/WorldEngineGG" target="_blank">
    <img alt="Twitter Follow" src="https://img.shields.io/twitter/follow/WorldEngineGG">
  </a>
</div>

## ⚠️ Work in Progress

The [quickstart](docs/quickstart.mdx) walks through a playable example. See
[modules and systems](docs/world/systems.mdx) for the Go API and
[clients](docs/world/clients.mdx) for Go, TypeScript, Three.js and Unity. The framework is under
active development and its APIs can change.

## Go packages

Start with [world](pkg/world) for modules, systems and ticks. Use
[worldtest](pkg/world/worldtest) to run the same game under a manual clock.

| Task | Package under `pkg/world` |
| --- | --- |
| Configure or embed a game server | [server](pkg/world/server) |
| Connect players and handle session events | [session](pkg/world/session) |
| Apply client state updates | [replica](pkg/world/replica) |
| Send messages between shards | [intershard](pkg/world/intershard) |
| Simulate 2D bodies and collisions | [physics](pkg/world/physics) |
| Record and replay ticks | [journal](pkg/world/journal) |
| Read wire schemas and codecs | [wire](pkg/world/wire) |
| Generate schemas and client code | [wiregen](pkg/world/wiregen) |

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
moon run world-engine:test           # Run all Go tests
moon run world-engine:test-ci        # Write coverage.out and junit.xml
TEST_SEED=123 moon run world-engine:test  # Replay a test seed
```

gotestsum runs through `go tool`. Failing tests log a seed for reproduction. Test tasks
aren't cached so randomized tests run each time.
Go's own compilation and test caches remain enabled.

To play the two [Three.js examples](docs/world/clients.mdx#javascript-and-typescript),
run `cd clients/typescript && npm ci && npm run dev` with Node 24 and Go installed.
The command starts the local shard and web app together. In that directory,
`npm test` exercises the client against a real shard and `npm run build` type-checks
the project and bundles the games. Run `npm run arena` to race a second tab
or a Unity player on the [same shard](docs/world/clients.mdx#shared-arena).

Generated clients have separate projects:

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

CI runs the same Go tasks as local development. The Box2D workflow retains
its separate architecture matrix and explicit `determinism-*` targets. Workflows select
explicit targets instead of `moon ci`, keeping the expensive determinism checks
in their dedicated matrix. Generated clients can be selected explicitly
on runners with their SDKs installed. Cleanup and formatting never run automatically.

### Amp orbs

`.agents/setup` installs the pinned Go and moon versions, Buf and the local
protobuf generators, then downloads Go dependencies. It is safe to rerun and
keeps the tools available in new login shells. `.agents/resume` checks the Go
and moon versions without installing anything. Neither script requires secrets.

Go unit tests use in-process services; no database or background server is needed.
Docker-backed CLI integration tests, the .NET SDK, and TypeScript client npm
dependencies are optional and are not provisioned by orb setup.
