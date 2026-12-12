# Cardinal v2 frame format

Status: **frozen**. Changes are append-only (new fields, new enum values, new messages).

Definitions: [`proto/worldengine/cardinal/v2/frame.proto`](../../../../proto/worldengine/cardinal/v2/frame.proto).
Generated bindings: `proto/gen/go/worldengine/cardinal/v2`, `proto/gen/ts/worldengine/cardinal/v2`,
`proto/gen/csharp/WorldEngine/Proto/Cardinal/V2`. This page says what the proto file cannot: what a
client does with each message, and how the opaque payloads are encoded.

## Stream

A session is one bidirectional stream of `ClientMessage` and `ServerMessage`. The RPC that carries
it belongs to the transport and is not defined here.

| Step | Direction | Message | Rule |
|---|---|---|---|
| 1 | client | `ClientHello` | First and only hello. Carries the client's `protocol_epoch` and `schema_hash` (both constants the generator emits) and the last `stream_epoch` it saw, or 0. |
| 2 | server | `ServerHello` | `status` other than `OK`, known or not, is a refusal and the stream ends. `UPDATE_REQUIRED` means the epochs differ, or the shard does not accept the client's `schema_hash` (the epoch rule below); `message` says which. |
| 3 | server | `Baseline` (1 or more) | Full visible state at one tick, as this stream would hold it had it been connected all along (see the note on rate-limited tables below). |
| 4 | server | `TickFrame` (many) | Deltas, increasing `tick`. |
| any time after 2 | client | `Command` | `seq` starts at 1 and counts up by 1. |

- **Epoch rule.** A shard serves a client only when `protocol_epoch` is equal. `schema_hash` is
  opaque bytes, compared for equality only. Inside one epoch a lock only adds to what its
  ancestors pinned, so a client generated from the shard's lock or from an ancestor of it reads
  and writes the shard's types, whatever its hash. That holds along one line of descent only: two
  locks generated separately from one ancestor (siblings) can give one type ID to two different
  types at the same epoch, and only their hashes differ. Each `cardinal.lock` records the schema
  hashes of its ancestors in its history. `world gen --check --released <git revision>` refuses a
  lock that does not descend from the released one, so a sibling does not ship, and a shard tells
  the hash of an ancestor's client from a sibling's by that history (`Catalog.AcceptsClient` in
  the Go wire package). A shard serves a client only when its `schema_hash` is that of the
  shard's lock or of an ancestor at the shard's epoch. It refuses the client of a sibling and the
  client of a newer revision of its lock, which it cannot tell apart, with `UPDATE_REQUIRED`.
- **Stream epoch.** Ticks, entity IDs and `seq` values are meaningful inside one `stream_epoch`. If
  `ServerHello.stream_epoch` differs from the value the client held, the client drops its state
  and fails every command still waiting for a reply.
- **Unknown things are skipped, never fatal:** a `type_id` the client has no type for, a field
  number it does not know, an enum value it does not know (an unknown `ReplyCode` is a failure,
  an unknown `HelloStatus` is a refusal).

## Entity IDs

`entity = uint64(index) << 32 | generation`. Both words always travel. Generations start at 1, so
entity 0 is never valid. In a frame an entity key is one entry in each of two packed `uint32`
columns, `indexes` and `generations`. Inside a payload an entity-typed field is `fixed64`.
Never narrow an entity to 32 bits.

## Applying a `Baseline`

1. If the previous server message was not a `Baseline` with `more = true`, clear every table and
   set every singleton to its zero value.
2. Apply `tables`, then `singletons`, exactly as a tick frame's upserts.
3. If `more` is false, the state is now complete as of `tick`. Until then it must not be shown.

A table replicated at less than tick rate sends a row's latest value only on its flush ticks. A
baseline carries, for such a table, the value last sent to the stream's peers, not the value the
shard holds at `tick`: the next flush then brings a late joiner to the same state as everyone
else. A client needs no special handling.

## Applying a `TickFrame`

Sections are applied in field-number order, whatever order they arrive in on the wire. Entries
inside a section are applied in the order they appear.

| Order | Field | Action |
|---|---|---|
| 1 | `upserts` | For each `TableUpserts`, for each `i`: decode `rows[i]` and store it as the row of entity `(indexes[i], generations[i])` in table `type_id`, replacing any row there. |
| 2 | `singletons` | Decode `value` and replace singleton `type_id`. |
| 3 | `events` | Decode and deliver each payload, batch by batch. Order across batches is not meaningful. |
| 4 | `deletes` | Remove the row of each listed entity from table `type_id`. A missing row is not an error. |
| 5 | `replies` | Complete the pending command with that `seq`. |
| 6 | `reset` | If set, the run was reset this tick. The `deletes` above already removed every row the session held. Forget anything else kept per entity: entity IDs start again from the first, so an ID in a later frame names a new entity even when an entity before the reset had it. |

- `indexes`, `generations` and `rows` (for deletes: `indexes` and `generations`) must have equal
  lengths. If they do not, the frame is malformed: close the stream.
- Events precede deletes so that an event about an entity destroyed this tick is handled while its
  rows are still there. Replies come last so a command's effects are visible when it completes.
- Ticks increase from frame to frame. Do not assume they are consecutive.
- A row is deleted both when it is gone and when this session may no longer see it. An upsert for
  a row the client already holds may carry an unchanged value.

## Payload encoding

`rows`, `value`, `payloads` and `Command.payload` each hold one protobuf message (proto3, no
length prefix: the enclosing `bytes` field gives the length). `world gen` emits a `.proto` file
for the game's types; code generated from it by stock `protoc` decodes and encodes these
payloads. Type IDs and field numbers are pinned in the game's `cardinal.lock` and never reused.

| Go type | Protobuf type | Notes |
|---|---|---|
| `bool` | `bool` | |
| `int8`, `int16`, `int32` | `sint32` | zigzag |
| `int`, `int64` | `sint64` | zigzag; plain `int` is 64-bit on the wire |
| `uint8`, `uint16`, `uint32` | `uint32` | |
| `uint`, `uint64` | `uint64` | |
| `float32` / `float64` | `float` / `double` | exact bits; every NaN is written as `0x7fc00000` / `0x7ff8000000000000` |
| `string` | `string` | |
| `cardinal.Entity` | `fixed64` | |
| `fixed.Fixed` | `sfixed64` | Q32.32 |
| a named type of one of the above | same as its underlying type | Go "enums" travel as plain numbers or strings |
| struct | message | one message per Go struct type |
| `cardinal.List[T]` | `repeated T` | packed for numeric and bool elements |
| `[N]T` | `repeated T` | absent when every element is zero, otherwise exactly N elements |
| `cardinal.List[byte]`, `[N]byte` | `bytes` | only for the unnamed `uint8` element type; a `[N]byte` holds no bytes (all zero) or exactly N |
| `cardinal.Map[K, V]` | `map<K, V>` | the shard writes entries in ascending key order |
| a registered type that is not a struct (`type Score int64`, `type Grid [4]int32`) | message with one field, `Value = 1` | as a field of another type it is just its value |

- **Zero values are not written** (proto3 implicit presence): a zero number (all bits zero, so
  `-0.0` is written), `false`, an empty string, an empty list or map, and a nested message all of
  whose fields are zero. A reader fills in zero for an absent field.
- **Elements keep their place.** A zero element of a `repeated` message or string field is
  written as an empty element.
- **Nested collections.** Protobuf has no list of lists. A collection directly inside another
  (`List[List[T]]`, `List[[N]T]`, `Map[K, List[T]]`, `[N]List[T]`, and so on) is wrapped in a
  message with a single field, number 1, holding the inner collection. The emitted `.proto` names
  these wrapper messages.
- **The shard reads liberally.** For `Command.payload` it accepts any valid protobuf encoding of
  the message: fields in any order, packed or unpacked, map entries in any order, explicit zeros.
  It rejects (`REPLY_CODE_MALFORMED`) a payload that is not valid protobuf, has the wrong wire
  type for a known field, has an integer that does not fit the Go field, has an array with a
  number of elements other than 0 or N, has a string that is not valid UTF-8, or nests messages
  more than 1000 deep.
- **The `.proto` file.** `world gen` writes one file per `cardinal.lock`, named after its protobuf
  package. Fields keep their Go names. A type whose wire name starts with the package
  (`combat.Health` in package `combat`) is message `Health`; any other (`pantry.Jar`) is the wire
  name with its dots turned into underscores (`pantry_Jar`). The wrapper of a collection nested in
  field `F` is the nested message `FItem`, with the single field `Items = 1`. Numbers the lock has
  retired appear as `reserved`.

## Held for later

`ClientHello` field 4 and `ServerHello` field 8 are reserved for a reconnect token. `ServerHello`
field 7 is reserved for per-table replication settings (sync rate). A reconnecting client gets a
new baseline today.

## Changes since the freeze

Clarifications that changed no meaning: the `[N]byte` length rule, the row for a registered type
that is not a struct, the UTF-8 and nesting-depth rejections, and the paragraph on the emitted
`.proto` file.

A correction to the epoch rule: it said that schemas inside an epoch differ by additions only,
which holds along one line of descent but not between sibling locks. Nothing on the wire changed;
the lock gained its history, and the rule now says what tells a sibling's client apart.

One addition, made when the core gained a reset of the run: `TickFrame.reset` (field 7), which an
older client skips. A frame built from a `ChangeSet` sets it from `ChangeSet.Reset`. Queues, which
the core gained at the same time, are state for snapshots only: nothing about them is in a frame,
and a queue's item type gets a type ID in `cardinal.lock` and a message in the `.proto` file like
any other registered type.

The same holds for outboxes, which the core gained later: the messages a shard has posted to other
shards and that are not yet acknowledged are state for snapshots only, and nothing about them is
in a frame. An outbox's message type is in `cardinal.lock` with the kind `outbox` and has a message
in the `.proto` file. A host encodes a posted message for the shard it is addressed to with that
type's codec, by the rules above.
