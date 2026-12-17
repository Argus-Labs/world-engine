# World CLI Developer Guide

This guide provides information for developers who want to contribute to the World CLI project.

## Prerequisites

- [Go 1.27.4](https://go.dev/doc/install) or later
- [Moonrepo](https://moonrepo.dev/docs/install) - Build system used for build, test, and lint commands
- [Docker](https://docs.docker.com/get-docker/) - Required for running services managed by World CLI
- [Docker Compose](https://docs.docker.com/compose/install/) - Required for multi-container Docker applications
- **Windows Users:** Windows Subsystem for Linux 2 (WSL2) is required for running World CLI on Windows

## Getting Started

### Clone the Repository

World CLI lives in the `cli/` directory of the World Engine repository and is part of its Go module. Clone it:

```bash
git clone https://github.com/Argus-Labs/world-engine.git
cd world-engine/cli
```

### Setup Development Environment

The World CLI uses Moonrepo as a task runner. Tasks live in the `cli` project; run them from anywhere in the repository:

```bash
moon run cli:build   # Build all packages
moon run cli:test    # Unit tests
moon run cli:lint    # golangci-lint with cli/.golangci.yaml
```

## Development Workflow

### Project Structure

Keep command-specific helpers beside the command. Use `cli/internal/` for private packages shared
by commands and services.

- `cmd/world/` - Entry point (`main.go`), module discovery (`module.go`) and hand-off to the CLI a project pins as a Go tool (`delegate*.go`)
- `commands/` - The commands, one package per group:
  - `root/` - The root command (`cmd.go`) and the project commands: `setup`, `docs`, `doctor`, `start`, `stop`, `purge`, `reload`, `logs`, `status`, `dev`, `check` and `build`
  - `gen/`, `vet/`, `replay/`, `schedule/` - `world gen`, `world vet`, `world replay` and `world schedule`
  - `debugger/` - Tick controls, state, schema inspection and sending dev commands
- `internal/` - Code only the CLI uses: the TUI components (`tui/`), terminal output (`printer/`), logging, telemetry, dependency checks, native shard execution (`shardbin/`), and the clients of a running shard (`debug/`, `shardclient/`)
  - `generate/` - Schema selection, validation and writes shared by `world gen` and `world check`
  - `worldtoml/` - Loads and validates `world.toml`
  - `docker/` - The Docker client and the service definitions (`service/`)
  - `local/` - Runs a world on Docker (containers, edge proxy, state purge)
  - `edge/` - The edge proxy that serves every shard at `/<project>/<instance>`
  - `scaffold/` - The templates `world setup` scaffolds, and the skill it writes into a project
  - `status/` - Pool status and log records shared by the CLI and the Docker runtime
  - `version/` - The World Engine version the CLI scaffolds and generates code for
- `moon.yml` - Moon task definitions for building, testing, and installing World CLI

### Running the CLI from Source

```bash
go run ./cmd/world --help
```

To try your local checkout inside a game project, point the project at it:

```bash
go mod edit -replace github.com/argus-labs/world-engine=/path/to/world-engine
world --help
```

With the `replace`, `world` hands the command to `go tool world`, which builds your checkout.

Drop the `replace` before committing the game project.

## Configuration

A project is configured by the `world.toml` in its root. `internal/worldtoml` decodes it, warns about keys it does not know, and validates it. Every template ships one: [`templates/basic/world.toml`](../templates/basic/world.toml) is a commented example.

The file holds:

- `organization` and `project` - The project's identifier. `world setup` sets `project` to the project's directory name
- `[[shards]]` - One table per shard: `id` (required; the shard's code is in `shards/<id>/` unless `path` says otherwise), `path` (must be a local relative path inside the project directory — absolute paths and `..` traversal are rejected), `pool_size`, `tick_rate`, `log_level`, `enable_otel`, `mode` and `resources`
- `[auth]` - Player authentication for `world dev` and `world start` using `mode` (`dev`, the default, or `argus`) and `url`
- `[[services]]` - Other containers `world start` runs beside the shards, from an `image` or built from the project's Go source at `path` (like shard paths, `path` must be a local relative path inside the project directory)

## Testing

### Running Tests

World CLI has both unit and integration tests:

```bash
moon run cli:test              # Unit tests
moon run cli:test-integration  # Integration tests (requires Docker)
moon run cli:test-ci           # Unit tests with coverage (coverage.out)
```

## Linting

### Running Linter

```bash
moon run cli:lint
```

## Pull Request Process

1. Create a feature branch from the `main` branch
2. Make your changes
3. Ensure tests pass: `moon run cli:test`
4. Ensure linting passes: `moon run cli:lint`
5. Push your changes and create a pull request
6. PR titles must follow the [conventional commit](https://www.conventionalcommits.org/) format
7. All tests and linting checks must pass with adequate coverage

## Additional Tools

### TUI Development

The World CLI uses the following libraries for terminal user interface development:

- [bubbletea](https://github.com/charmbracelet/bubbletea) - A framework for building terminal apps
- [lipgloss](https://github.com/charmbracelet/lipgloss) - Style definitions for terminal applications

### Docker Services

`world start` runs these containers for a project (`internal/docker/service` defines them):

1. **Shards**: One container per shard instance, built from the project's source with `internal/docker/world.Dockerfile`
2. **NATS**: Carries the messages shards send each other
3. **Postgres**: The project database, unless a `[[services]]` entry with `config_db = true` provides it
4. **Services**: The `[[services]]` entries of `world.toml`

The edge proxy is not a container: it runs inside `world start` and serves every shard at `http://localhost:8080/<project>/<instance>`.

## Troubleshooting

### Doctor Command

The World CLI includes a `doctor` command to check your system for dependencies and configuration issues:

```bash
world doctor --docker
```

This command checks for required tools and services, and provides guidance on fixing any issues found.
