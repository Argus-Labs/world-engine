# Move a game to the World import path

The Go module remains `github.com/argus-labs/world-engine`. The framework package
moved from `github.com/argus-labs/world-engine/pkg/world` to
`github.com/argus-labs/world-engine/world`, including its subpackages.

Start from a clean game checkout. From the updated engine checkout run
`go run ./tools/migrate-world /absolute/path/to/game`. The tool updates Go
imports, including those in checked-in generated files. It skips vendored
dependencies, hidden directories, symlinks and node_modules. Running it twice is safe.

In the game, point the existing World Engine module requirement at the updated
release or a local checkout. Then run `go mod tidy`, `go tool world gen` and
`go tool world check` with the project's pinned CLI. Inspect the diff. The
import migration alone should leave `world.lock` unchanged. Existing projects
using `shards/<id>` need no directory changes.

Imports of `pkg/box2d` and `pkg/immutable` stay valid. The old CLI helpers
under `cli/pkg` and the engine's assert, telemetry and micro packages are now
internal. The repository's test helpers moved from `pkg/testutils` to
`tests/testutil`. Downstream code importing those directly needs
a manual migration. Use the CLI for project operations, the server configuration
for telemetry and the public `world/intershard` package for shard messaging.
