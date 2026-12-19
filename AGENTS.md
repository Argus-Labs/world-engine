# World Engine

## Pull requests

Before drafting, filing, or updating a pull request, read and follow
[file-pr](.agents/skills/file-pr/SKILL.md). Use the repository PR template,
include reviewed screenshots or recordings when useful and feasible (otherwise omit the
`Screenshot / Recordings` section), and record the premise, verification, caveats, AI authorship, and human contributions.

## Development and verification

Use the toolchain versions pinned in `.prototools` and `go.mod`. See [README.md](README.md#development) for setup. Moon task definitions live in [moon.yml](moon.yml).

Run commands from the repository root:

```sh
moon run world-engine:build        # Build the runtime, libraries, and templates
moon run world-engine:lint         # Lint Go packages with .golangci.yaml
moon run world-engine:test         # Test Go packages
moon run world-engine:test-ci      # Run Go tests with coverage and JUnit reports
moon run world-engine:test-race    # Race-test runtime, sessions, sync, snapshots, physics, templates, CLI
moon run world-engine:test-release # Run pkg/immutable tests with assertions compiled out
moon run world-engine:schema-check # Check template and example schema.json and generated client bindings
moon run world-engine:world-allocs # Assert zero hot-path allocations in plain build
moon run cli:build                 # Build the slim World CLI (gen, dev, debug)
moon run cli:lint                  # Lint cli/ with cli/.golangci.yaml
moon run cli:test                  # Run World CLI tests
moon run conformance:test          # Check cross-runtime Go/TS/C# protocol conformance
moon run sdk-typescript:test       # Test the zero-dep TypeScript SDK
moon run sdk-csharp:test           # Test the zero-dep C# runtime and WebSocket transport
moon run examples:check            # Check all example schema.json and client bindings
moon run examples:test             # Run playable examples against live Go shards
```

For focused checks, use `go test -race ./world/<package>/...`. Reproduce a failing randomized test with its logged seed (`TEST_SEED=123 moon run world-engine:test`).

For Box2D changes, run the `determinism-*` tasks defined in [moon.yml](moon.yml). Keep formatting and lint rules aligned with `.golangci.yaml`. Choose checks appropriate to the change and report their results, including any failures or checks that could not run.
