# physics2d test suite

Headless Cardinal tests that exercise `pkg/plugin/physics2d` against Box2D's
documented behavior. No NATS, no Redis, no Docker; `moon run world-engine:test`
runs it alongside the rest of `./pkg/...`.

```sh
go test ./pkg/plugin/physics2d/test/                 # everything
go test ./pkg/plugin/physics2d/test/ -run TestFlags  # one scenario
```

## What runs

| File | Tests | Pins |
|---|---|---|
| `scenarios_basics_test.go` | `TestDefaults`, `TestShapes`, `TestBodyTypes`, `TestFlags` | Constructor/literal/JSON defaults in simulation and MessagePack round-trip; all 7 `ShapeType`s; static/dynamic/kinematic/manual writeback and collision rules; all body flags, CCD, damping, 400 m/s clamp, teleport + explicit sleep |
| `scenarios_interaction_test.go` | `TestMaterial`, `TestFiltering`, `TestSensors`, `TestContacts`, `TestCompound` | Friction `sqrt(a*b)`, restitution `max(a,b)`, density->mass; 64-bit category/mask/group filtering; trigger routing & mid-overlap destroy; world-space contact payloads & lifecycle; compound offsets, rotations, slots, COM, `[-π, π]` angle wrapping |
| `scenarios_runtime_test.go` | `TestQueries`, `TestLifecycle`, `TestStability`, `TestReset` | `Raycast`, narrow-phase `OverlapAABB`, `CircleSweep`, `IncludeSensors`; mid-run create/destroy/resize/refilter/retype/retune; 10-box stack, deep overlap, scale extremes, 6 km from origin; `Plugin.Reset` rebuild semantics |
| `exhaustive_matrix_test.go` | `TestExhaustiveBodyMatrix` | Every body type × every shape type × every combination of the 5 body flags (896 bodies): engine readback, lossless MessagePack round-trip, and `Plugin.Reset` parity (plus pinned `knownDivergence` for dynamic line shapes) |
| `random_scenes_test.go` | `TestRandomScenes` | Seeded random scenes over a static floor (`PHYSICS2D_E2E_SCENE_SEED=<hex>` to reproduce): lossless wire round-trip, no solid dynamic tunneling, identical digest across repeated runs and `Workers: 4` |
| `restore_test.go` | `TestRestore` | Full `World.Snapshot`/`World.Restore` MessagePack snapshot round-trip in Cardinal's real Init-then-restore order, with and without `Plugin.Reset`, verifying exact deserialization, awake mirroring, and bounded post-restore drift |
| `determinism_test.go` | `TestDigestIsWorkerInvariant` | Substantial multi-body scene (180+ bodies across stacks, all shapes, compounds, kinematic/manual bodies, sensors, filters, mutations, and `Plugin.Reset`) hashed twice at `Workers: 0` and once at `Workers: 4` |
| `repro_test.go` | `TestReproUntrackedVelocityRelease` | Parity between `ReconcileFromECS` and `FullRebuildFromECS` when releasing `Manual` or `Static` bodies to `Dynamic` or `Kinematic` without rewriting `Velocity2D` |
| `hostile_test.go` | `TestHostile` | Each crash-prone shape and destroy-during-contact case isolated in its own child process (`TestHostileChild`, `PHYSICS2D_E2E_HOSTILE_CASE`), keeping `knownFailures["zero-extent-box"]` pinned |

Every test above runs in its own isolated headless `cardinal.World` in parallel, checks
every body for NaN/Inf on every tick, and uses standard `testing.T` + `testify`
assertions with no custom harness or linter exemptions required.

The same package also holds the golden-trace fixtures (`golden_trace_test.go`,
`testdata/`) and the plugin API tests, which run through `cardinaltest.NewTestWorld`
(see `utils_test.go`).
