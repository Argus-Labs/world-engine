---
name: world-local-dev
description: Run, check and debug this World Engine game with the `world` CLI. Use for "start the game", "regenerate world.lock", "world gen says out of date", "my shard won't come up", "show me the logs", "replay the journal", "reset the world state", "stop everything".
---

# World Engine local development

- Use the project’s pinned CLI. Inside the module, run `world` or `go tool world`.
  Local game commands find the nearest `world.toml` within the module. Run Docker
  commands from the project root.
- Use `world check --json` after edits. Read the exit status and the last step. On failure,
  fix that step and rerun. Use `world vet --json` for individual findings.
- Read each shard's `path` in `world.toml` to find its `main.go`. The default is `shards/<id>`.
  The single-shard starters use `server/`. The multi-shard starter uses `server/<id>/`.
  Edit gameplay in the package containing `world.lock`, such as `server/game`. Preserve the
  `//world:game` marker on its module factory when changing the manifest.
- `world start` runs the game as Docker containers: one network, one NATS and one Postgres per
  project, and one container per shard instance. A reverse proxy inside the `world start`
  process serves every shard on `localhost:8080`.

## After changing game code

Run these in the project directory. None of them needs Docker.

- When registered types change, run `world gen` or wait for `world dev --watch` to
  regenerate. Review the diff including any bindings configured under `[clients]`.
  Pass explicit packages to `world gen` to target one schema.
- Before a release, use `world check --race --released <tag> --json` on a platform with cgo
  and Go race detection. Confirm the report compared each existing lock. For a moved lock
  pass `--released <tag>:<old-path>` with the corresponding shard packages to `world gen --check`.
- For system changes, inspect stage order with `world schedule [shard] --json`.
- `world check` checks generated files, builds each shard, runs tests and enforces determinism.
- Generate `world.lock`, `wire.gen.go`, the `.proto` file and client bindings together.
  Never edit them by hand. Commit them with the change that caused them.
- **A breaking change:** `world gen` refuses a change that breaks the wire protocol (a removed or
  retyped field, a removed type). For a rename, pass `--rename FROM=TO`. Otherwise ask the user
  before passing `--allow-breaking`. A breaking change to a type clients receive raises the
  protocol epoch, and clients generated before it are refused; one to a private type does not,
  but the data the shard stored under the old type is still lost.
- **Several shards:** name the shard in `world schedule` and `world replay`. A type that two
  shards exchange is in both locks: run `world gen` at the project root.

## Run it

| Goal | Command | Notes |
|---|---|---|
| Check prerequisites | `world doctor --docker` | Git, Go, Docker daemon |
| Build and run everything | `world start` | Starts NATS + Postgres, builds `<project>-<shard>-shard` images, one container per `[[shards]]` instance, then opens the log picker on a terminal. **Stays attached: Ctrl+C stops every container (data kept)** |
| Rebuild and roll shards | `world reload [instance…]` | Rebuilds the image and recreates the containers; state kept. Instances are `game`, `game-2`, …. Fails if a shard does not come back up, so a non-zero exit means check its logs |
| Rebuild from a clean world | `world reload --purge [instance…]` | Removes the pool's containers, wipes the named instances' journals, recreates on the new image. The shards start again from tick 0 |
| Logs | `world logs [instance] --tail 100 --json` | One JSON object per line. Only add `--follow` when streaming is intended. |
| Pause, step, resume | `world debug pause`, `world debug step --ticks N`, `world debug resume` | Every shard of `world.toml`, or `--shards game,game-2`. For a shard outside `world start`, pass `--url` with its management listener |
| Reset a shard to tick 0 | `world debug reset` | Works only when the game's modules include `server.DebugModule()` (add it in `Modules()`, then `world gen`). Otherwise use `world reload --purge` |
| Stop, keep data | `world stop` | Stops all containers; volumes stay |
| Delete the world | `world purge` | Removes containers, volumes and the network. `--image` also prunes the built images |

Everything is also visible with plain Docker: `docker ps -a --filter label=world.argus.gg/project=<project>`,
`docker logs <project>-<instance>-shard`, `docker volume ls --filter name=<project>-`,
`docker network inspect world-<project>` (the network is prefixed; a bare `host`/`bridge`/`none`
project name would otherwise be a Docker built-in).

### One shard without Docker

```sh
world dev <shard>
```

- Omit the ID for a single shard. This stays attached. Wait for `Ready` before connecting.
- For edits, run `world dev <shard> --watch` with `WORLD_JOURNAL_DIR` unset. Every successful
  rebuild starts a fresh playtest. A failed build leaves the old one running. Wait for
  the next ready event before testing the change. Launch any graphical client separately.
- For an isolated test, use `world dev --ephemeral --json --listen 127.0.0.1:0 --management 127.0.0.1:0`
  with `WORLD_JOURNAL_DIR` unset. Read the first stdout line for the ready event, `address`
  and `management_address`. The temporary journal is removed on exit.
- Probe `/readyz` on the player port before connecting. A paused shard stays live at `/livez` and
  returns 503 at `/readyz` until a tick runs after resume.
- Use `world debug step --local --ticks 5 --json` on the default management port.
- Stop with Ctrl+C. Keep the default `journal/<instance>` out of version control.
  Both `--watch` and `--ephemeral` discard their temporary journals on exit.
- Drive it with `world debug pause --url http://127.0.0.1:5001` and the other debug commands: the
  debug service is on the management listener, never on the address players reach. A listener
  started with `WORLD_MANAGEMENT_TOKEN` needs `--token` (or the same variable).
- Two shards on one machine need a `WORLD_LISTEN` and a `WORLD_MANAGEMENT_LISTEN` each.
- A game with several shards needs the project's NATS to deliver messages between them. Without
  it each shard still serves its players and keeps what it posts until NATS is there.

## Where things are

- Shard API: `http://localhost:8080/<project>/<instance>` (the edge proxy in `world start`).
  Instances are `<shard>`, `<shard>-2`, … for `pool_size > 1`. The same path works against a
  hosted environment.
- Each shard is also on `127.0.0.1:8081`, `8082`, … in `world.toml` order (direct, no proxy).
- Shard state: each instance keeps a journal (a log of every tick's inputs, and snapshots) in the
  Docker volume `<project>-<instance>-shard-journal`, mounted at `/journal`. A shard that
  restarts continues from it.
- NATS: `nats://127.0.0.1:4222`. Project DB: `localhost:5432`, user/password `postgres`,
  database `<project>`. Created for every project unless a `[[services]]` entry sets
  `config_db = true` and brings its own.
- Each shard's management listener is on `127.0.0.1:15001`, `15002`, … in `world.toml` order. It
  serves the DebugService (pause, step, reset, state) and the operations of the links between
  shards, never the shard URL, and requires a token that `world start` generates and keeps in the
  container's environment. `world debug` and the log view’s hotkeys find the
  listener and the token themselves. `world start` enables the DebugService;
  `world start --no-debug` leaves it off.

## Replay a journal

`world replay` runs every logged tick again on the shard's code and compares each tick's state
digest with the logged one.

- **A journal from `world start`:** stop the world, then replay by the shard's ID or instance ID.
  The image that last ran on the journal replays it from the instance's volume, under the
  container's environment, so the ticks that build wrote are verified:

  ```sh
  world stop
  world replay <shard>
  ```

- After stopping `world dev`, run `world replay <shard> --local --json` with the same
  environment. If you passed `--journal DIR` to dev, pass that flag in place of `--local`.
- **A journal from `go run`:** replay by the shard's package, with the same `WORLD_*` variables
  the run had, for example `world replay ./server --journal DIR`.
- **Exit status:** 0 every tick verified; 1 a tick diverged (the report names the first); 2 the
  replay could not run; 3 nothing diverged and some ticks were not verified (`--allow-unverified`
  makes it 0).
- **A divergence** means the code no longer does what it did when the journal was written, or a
  system is not deterministic. Run `world vet --enforce` first.
- **Ticks not verified** were written by another build or configuration than the one replaying, or
  are the open tail of a shard killed mid-tick. Replay a `world start` journal without `--journal`
  to replay it on its own build.
- **The journal must not be in use.** Stop the shard before replaying.

## Signing in

Shards authenticate players the way `world.toml` says. Without an `[auth]` section
they run dev auth: the `X-Player-Id` header names the player, so no auth service is
involved and each identity is its own player.

```toml
[auth]
mode = "argus"              # default is "dev"
url = "https://api.argus.dev"  # required for argus; ignored for dev
```

`argus` makes a local world behave like a hosted one: shards validate real Argus Auth
tokens issued for `<organization>/<project>`. Both `world dev` and `world start` derive
that game ID from `world.toml`. For `world dev`, check for overrides in `WORLD_AUTH_MODE`,
`WORLD_ARGUS_AUTH_URL` and `WORLD_ARGUS_AUTH_GAME_ID` if the service or game ID differs
from the project. The shards must reach `url` at startup. `world debug send` uses dev player authentication. Inspection and tick
controls use the management listener and its token.

## Inspect a running World shard

- For `world dev`, use `--local`. For Docker, run `world status --json` and select one
  instance with `--instance ID`. On custom ports use `--url` for management and `--api`
  for the player endpoint when sending.
- Run `world debug inspect --local --json` for types and systems. Add a wire type
  after `inspect` to get its JSON schema.
- Read `world debug state --local --json` for `tick_height`, `is_paused` and values.
  Name specific types after `state` to limit output. Decode each row’s `json` string.
- To exercise a command in dev mode, run
  `world debug send TYPE 'PAYLOAD' --player ID --local --json`. A `queued` result
  waits for a tick. Step or resume before checking state. Each send opens a session.
- Tick controls return a JSON array with `--json`. Check each instance’s `ok`.
  Step and pause include `tick`. A step automatically pauses a running shard.

## Rules for agents

- Leaving `world start` (Ctrl+C or quitting the picker) stops the world. Keep it running in
  its own terminal while testing; use `world logs` and `world reload` from another one.
- Do not `docker run` or `docker rm` shard containers by hand next to a running `world start`;
  change `world.toml` and run `world reload`.
- `world purge` and `world reload --purge` delete player and world state. Ask before running
  either unless the user said "reset" or "start over".
- Ports 8080, 4222, 5432, 8081… and 15001… are per machine, so one project runs at a time.

## When something fails

| Message | Cause | Do |
|---|---|---|
| `the shard's types do not match world.lock` at startup, or `out of date` from `world gen --check` | A registered type changed and the generated files did not | `world gen <game package>`, commit the result, `world reload` |
| `world gen` stops on a breaking change | A field or type was removed or retyped | See "A breaking change" above |
| `a reset needs server.DebugModule()` from `world debug reset` | The game's modules do not include the debug module | Add `server.DebugModule()` to the modules and run `world gen`, or use `world reload --purge` |
| `written by another build` in a `world replay` report (exit 3) | The replay ran on another build or configuration than the one that wrote the journal | Replay a `world start` journal with `world replay <shard>`, without `--journal`, and a `go run` journal by package, with the variables the run had |
| `edge cannot listen on 127.0.0.1:8080` | Another process owns the port (an old `world start`, another proxy, or the k3d cluster an older CLI left behind) | `lsof -i :8080`; stop the other listener. For k3d: `k3d cluster delete world-engine` |
| `port is already allocated` on 4222 / 5432 | A local NATS or Postgres, another project's containers, or an old k3d cluster | `lsof -i :<the port in the message>`; stop it, `world stop` the other project, or `k3d cluster delete world-engine` |
| `the shard list in world.toml changed since world start` from `world reload` | An instance was added or moved; the proxy in `world start` routes from the list it started with | Stop and start the world again (Ctrl+C in the `world start` terminal, then `world start`) |
| `timeout waiting for <project>-nats` / `-db to become ready` | Container started but never healthy | `docker logs` the container the message names, not the other one; if its volume is corrupt, `world purge` — ask first, it wipes all state |
| Shard container `exited` right after start | Game code panics, the lock is stale, or the journal cannot be read | `world logs` → the shard, and act on the message. A journal the new code cannot continue from needs `world reload --purge <instance>` — ask first, it wipes that instance's state |
| An auth-header error from a client | The world runs dev auth and the client sent an Argus token | Send the dev header, or set `[auth] mode = "argus"` in `world.toml` |
| `failed to create keyfunc` on startup | `[auth].url` is wrong or unreachable from the container | `curl <url>/auth/jwks`; it must answer 200 |
| `build constraints exclude all Go files … cgo` | The shard needs cgo; `world start` builds with `CGO_ENABLED=0` | Not supported by `world start` yet |
| `world is not running` from the log picker or `world reload` | The project's NATS container is not running, so no world was started here | `world start` first |
