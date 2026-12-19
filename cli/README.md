# World CLI

Slim v4 command-line tool for World Engine shards.

## Commands

- `world gen` — sync `schema.json` (enforcing append-only compatibility) and emit zero-dependency TypeScript (`game.gen.ts`) and C# (`Game.g.cs`) client bindings from `--pkg`, `--binary`, or `--from http://.../schema`.
- `world dev` — watch Go source files, rebuild and run the shard with `--dev`, and automatically regenerate client bindings from `/schema`.
- `world debug` — inspect a running shard over its admin HTTP/JSON API (`info`, `state`, `schema`, `metrics`, `command`).
