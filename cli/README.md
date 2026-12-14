# World CLI

Build, test and debug World Engine games. The single-shard loop
needs Go 1.27.4 and Git. Use WSL2 on Windows.

## Start a game from this checkout

```sh
go run ./cli/cmd/world setup ../my-game
cd ../my-game
go tool world check
go tool world dev --watch
```

For the shorter `world` commands below, run `go install ./cli/cmd/world` from
the engine checkout and put your Go binary directory on `PATH`. Inside a game,
`world` selects the version pinned in `go.mod`. You can also use `go tool world`
throughout.

Setup requires a new directory. It defaults to the basic example. Use `-t bare` for
an empty module or `-t demo` for two shards. A development build uses the local
templates at the World Engine repository root and fetches `main` elsewhere.
A release build uses the matching release tag. Pass `--template-dir PATH` to
choose a checkout explicitly. Local templates add a Go module replacement
pointing at the checkout.

For typed client bindings, add `--client typescript`, `--client csharp` or
`--client typescript,csharp` to setup. This generates each shard's bindings under
`client/<language>/generated` and records the destinations in `world.toml`.
Change those paths to match your client layout. You choose the renderer and
run it separately. Omit `--client` for a server-only project.

## Edit and verify

- Run `world dev --watch [shard]` (or `world dev -w`) for a loopback playtest. It runs `world gen`
  for the project, builds the selected shard and starts it. Save a Go source file
  to repeat that sequence. Each successful restart disconnects players and starts
  a fresh temporary journal. Generation or build errors leave the last working
  process running. Fix the error and save again. Review the generated diff before
  committing. A breaking schema edit still needs an explicit `world gen` decision.
- Watch mode requires a shard declared in `world.toml`. It watches the project
  tree for Go sources, module files, `world.toml` and wire locks. A test-only edit
  retries a failed build and leaves a healthy playtest alone. The watcher ignores
  generated Go codecs, `client/`, hidden files, dependencies and journal directories.
  Run your client separately. Restart manually for changes outside the project
  tree, embedded assets or environment variables.
- Run `world gen` after changing registered types. Review and commit the generated
  lock, Go codecs and protobuf schema. The command checks each shard tree in
  `world.toml` separately. Pass packages explicitly for a custom layout, for example
  `world gen ./server/...`. An explicit list shares a single lock.
- Run `world check` to check generated files, build each shard without leaving
  binaries behind, run `go test ./...` and enforce determinism rules. It stops
  at the first failure. The JSON report names these steps `gen`, `build`, `test`
  and `vet`. Match on the step name when parsing a report.
  Use `world vet --json` for structured findings and `world schedule` for system order.
- For a release, use `world check --race --released origin/main --json`. Fetch the
  revision first. The race detector needs a supported platform with cgo enabled.
  Repeat `--released` to check more than one release. The generation step lists
  the locks it compared and flags new paths without a previous lock. For a moved
  lock, give the old path explicitly, such as `--released v1:server/game/world.lock`.
  A missing explicit path fails the check.
- Run `world dev [shard]` to keep the journal for replay. It runs in the foreground
  with debugging enabled. Restart after edits. Pass `--journal DIR` for a separate history.
  For a disposable playtest, use `world dev --ephemeral`. It removes the temporary
  journal on exit. Leave `--journal` and `WORLD_JOURNAL_DIR` unset with either
  `--ephemeral` or `--watch`.

Run `check`, `dev`, `gen`, `vet`, `schedule` or `replay` from anywhere inside
the game, or pass `-C DIR` to start there. The CLI finds the nearest `world.toml`
within the same Go module, workspace and Git checkout. For example, `world check`
in `server/game` checks the whole project, including configured clients.
Explicit package paths such as `world vet .` are relative to the starting directory.
An explicit `--journal` is relative to your current working directory.

Both `world dev` and `world start` read `[auth]` from `world.toml`. To use Argus
accounts, set `mode = "argus"` and `url` to your Argus service root. Both commands
derive the game ID from `organization/project`. Explicit `WORLD_AUTH_MODE`,
`WORLD_ARGUS_AUTH_URL` and `WORLD_ARGUS_AUTH_GAME_ID` values override these settings
in `world dev`. See [player sign-in](../docs/world/clients.mdx#player-sign-in).

After the first tick, `world dev` prints the player URL and a working `world inspect`
command. In a second terminal, try the tick controls.

```sh
world pause
world step
world step 5
world resume
```

`world step` advances one tick and stays paused. It pauses a running shard first,
so you can skip `world pause`. To reset to tick zero, `world reset` requires the
game's debug module.

Stop a recorded `world dev` run with Ctrl+C, then run `world replay`.
It honors `WORLD_JOURNAL_DIR` and otherwise uses the project's `journal/<instance>`.
If you chose a custom `--journal DIR`, pass the same flag to replay.
For a stopped Docker shard use `world replay game --docker`.
Replay verifies the build and configuration that wrote the journal. Keep the same shard
ID and environment. See the [quickstart](../docs/quickstart.mdx) for a complete feature.

## Start a shard from a test or client launcher

```sh
world dev --ephemeral --json --listen 127.0.0.1:0 --management 127.0.0.1:0
```

Read one line from stdout while the process stays running. After the first successful
tick the CLI reports `event: "ready"`, the actual `address`, `tick_rate`, and `journal`
directory. A configured project adds `project` and `shard`. The optional
`management_address` is present only if that listener is running. Both addresses
include the port. The launcher can now connect its client to `http://<address>`.
See the [example launcher](../examples/tools/shard.ts).

With `--watch --json`, read one JSON line per successful start. Reconnect after
each ready event. With port zero, the new process can have different addresses.

Logs go to stderr at any log level or format. Keep game output on stderr too.
If the process exits before readiness, read stderr for the failure. Send SIGINT
or SIGTERM and wait for exit to finish cleanup.

For ongoing [health checks](../docs/world/journal.mdx#health-checks), use the
player port's `/readyz` and `/livez`. Docker status and reload check `/readyz`
and also accept 404 from older shards without this endpoint.

## Run the whole project

Run `world doctor --docker` before `world start`. With a local checkout replacement
in `go.mod`, start and reload automatically stage dependencies in the Docker build
context. They leave your project unchanged. An existing `vendor/` directory takes
precedence. If you maintain one, refresh it with `go mod vendor` after dependency
edits so the project CLI and the Docker build see the same version.

Start keeps the edge proxy attached and serves shards at
`http://localhost:8080/<project>/<instance>`. In a terminal it opens the log picker.
With redirected input or output it waits for a signal. Use `world reload [instance]`
to rebuild and `world logs game --tail 50` to read recent output. Ctrl+C stops the
containers and preserves data. **`world purge` deletes Docker state for the project.**

## Inspect a running game

For the basic template running under `world dev`, try these from another terminal.

```sh
world inspect
world inspect AttackPlayer
world send AttackPlayer '{"Target":"default-3","Damage":5}'
world state Health
```

`inspect` lists registered types and systems in execution order. Pass a type name
for its JSON schema. `state` shows the current tick and row values alongside entity
IDs, owners and parents. Pass one or more types to focus the output.

Use short names when unique, or qualify them as `game.Health`. `world send`
uses dev player authentication and opens a session per invocation. The default
player is `dev`. Choose another with `-p lee` or `--player lee`. An omitted
payload means `{}`. A queued command runs on the next tick. A rejection returns
a nonzero exit code.

### Choose the server

- By default, live commands use `world dev`. If both terminals share
  `WORLD_MANAGEMENT_LISTEN` and `WORLD_LISTEN`, the CLI follows those local
  ports. For a custom server or an OS-assigned port, use `--url http://HOST:PORT`
  for management. Also pass `--api http://HOST:PORT` for the player endpoint when sending.
- For `world start`, use `world status` to list instances. Choose one with
  `--instance game`. The tick controls also accept `--instance game,game-2`.
  `--docker` without an ID controls **every** instance for pause, step, resume
  and reset. Inspect, state and send always require a single target.
- Existing `world debug` and `world db` commands still default to Docker.
  The old `--local` and `--ticks` flags continue to work. Scripts replaying
  a Docker volume must now add `--docker`.

For scripts, add `--json`. Unfiltered inspection includes the full lock and
system access lists. State uses protobuf JSON with the original field names,
binary payloads and wide integers as strings. Decode each row's `json` field for its value.

## Scripts and agents

- `world` prints the command list. Use `world <command> --help` for flags.
- `--json` on setup, doctor, gen, check, status, schedule, vet, replay and debug actions
  returns one JSON value on stdout when a report is available. Diagnostics go to
  stderr, including with `--verbose`. A command that cannot run may leave stdout empty.
- `world logs --json` returns one JSON object per line. It exits after the tail
  unless you add `--follow`. Plain piped logs also finish by default.
- Check the exit status. Zero means success. One means failure, two indicates
  invalid usage or a check that could not run, and three means replay found no
  divergence but could not verify every tick. Interrupting `world dev` or
  `world start` returns 130. A shutdown failure still reports an error.
  Standalone `world vet` reports findings without failing unless given `--enforce`.
- Agents run the same commands as developers. Setup installs
  [local development instructions](internal/scaffold/templates/skills/world-local-dev/SKILL.md)
  for agents in both `.agents/skills` and `.claude/skills`.
