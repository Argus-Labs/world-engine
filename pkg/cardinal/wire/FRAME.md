# Cardinal v2 frame format

Status: **frozen**. Changes are append-only (new fields, new enum values, new messages).

Definitions: [`proto/worldengine/cardinal/v2/frame.proto`](../../../proto/worldengine/cardinal/v2/frame.proto).
Generated bindings: `proto/gen/go/worldengine/cardinal/v2`, `proto/gen/ts/worldengine/cardinal/v2`,
`proto/gen/csharp/WorldEngine/Proto/Cardinal/V2`. This page says what the proto file cannot: what a
client does with each message, and how the opaque payloads are encoded.

## Stream

A session is one bidirectional stream of `ClientMessage` and `ServerMessage`. The RPC that carries
it belongs to the transport and is not defined here.

| Step | Direction | Message | Rule |
|---|---|---|---|
| 1 | client | `ClientHello` | First and only hello. Carries the client's `protocol_epoch` and `schema_hash` (both constants the generator emits), the last `stream_epoch` it saw, or 0, and the `reconnect_token` it got with it, or the field with no bytes in it (see [Reconnecting](#reconnecting)). |
| 2 | server | `ServerHello` | `status` other than `OK`, known or not, is a refusal and the stream ends. `UPDATE_REQUIRED` is the refusal of a client the shard cannot serve: its `protocol_epoch` is older or newer than the shard's, its hello has no `schema_hash`, or the hash is neither that of the shard's lock nor that of an ancestor at the shard's epoch (the epoch rule below); `message` says which. An accepted hello names the `stream_epoch` and the `reconnect_token` of the session. |
| 3 | server | `Baseline` (1 or more) | Full visible state at one tick, as this stream would hold it had it been connected all along (see the note on rate-limited tables below). |
| 4 | server | `TickFrame` (many) | Deltas, increasing `tick`. |
| any time after 3 | server | `ReplyBatch` | Replies to the session's durable commands, outside the frames. See [Durable commands](#durable-commands). |
| any time after 2 | client | `Command` | `seq` starts at 1 and counts up by 1. See [Commands](#commands). |
| last, after 2 | server | `Goodbye` | The shard ends the session, and says why. Nothing follows it but the end of the stream. The client answers it by closing its sending half (see [The goodbye](#the-goodbye)). |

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
  A `ServerHello` with status `OK` and a `protocol_epoch` that is not the client's breaks the
  protocol.
- **Stream epoch.** Ticks and entity IDs are meaningful inside one `stream_epoch`. If
  `ServerHello.stream_epoch` differs from the value the client held, the client drops its state.
  What becomes of its `seq` values and of the commands still waiting for a reply is decided by
  the `reconnect_token`: see [Reconnecting](#reconnecting).
- **Unknown things are skipped, never fatal:** a member of `ServerMessage` the client does not
  know (a message with no member at all included), a `type_id` the client has no type for, a
  field number it does not know, an enum value it does not know (an unknown `ReplyCode` is a
  failure, an unknown `HelloStatus` is a refusal). A skipped table entry must still have lists of
  equal lengths.
- **A `type_id` of another kind than its section** (a component's ID in `events`, say) cannot
  come from a correct shard, because IDs are never reused. A client skips it like an ID it does
  not know. `replica.Mirror`, the Go test oracle that holds its shard's whole catalog, refuses it
  as malformed instead, so that a shard that writes one is caught in the shard's own tests.
- **Protocol errors close the stream.** A message that is not valid protobuf, a payload of a
  known type that does not decode, and a message that breaks a rule on this page (each such rule
  says "malformed" or "breaks the protocol") leave the client's state undefined: it closes the
  stream and fails its waiting commands. It may open a new stream, whose baseline replaces what
  it holds. The order of messages is part of the protocol: a second `ServerHello` on one stream, a
  `Baseline`, `TickFrame` or `ReplyBatch` before the `ServerHello`, and a `TickFrame` or
  `ReplyBatch` before a complete baseline each break it.

## Entity IDs

`entity = uint64(index) << 32 | generation`. Both words always travel. Generations start at 1, so
entity 0 is never valid. In a frame an entity key is one entry in each of two packed `uint32`
columns, `indexes` and `generations`. Inside a payload an entity-typed field is `fixed64`.
Never narrow an entity to 32 bits.

A row whose key has generation 0 names no entity: an upsert of one, in a table the client knows,
is malformed. A delete of one names no row a client can hold, and is ignored like any delete of a
row it does not hold.

## Applying a `Baseline`

1. If the previous server message was not a `Baseline` with `more = true`, clear every table and
   set every singleton to its zero value.
2. Apply `tables`, then `singletons`, exactly as a tick frame's upserts.
3. If `more` is false, the state is now complete as of `tick`. Until then it must not be shown.

- **The parts of one baseline are of one tick.** A part whose `tick` differs from the part
  before it is malformed. A shard splits a baseline that is too large for one message; how many
  parts there are and what each holds is the shard's choice.
- **A baseline may come at any time after the hello**, not only first: a shard that can no
  longer bring a session up to date with deltas sends a new one in the middle of the stream. Rule
  1 makes it replace everything the client holds, and tick frames follow it as they follow the
  first. Its `tick` may be any value, lower than the client's included. Commands that wait for a
  reply go on waiting.
- A `TickFrame` between the parts of a baseline breaks the protocol.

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
| 5 | `replies` | Complete the pending command with that `seq`. A reply whose `seq` no command is waiting under is ignored. |
| 6 | `reset` | If set, the run was reset this tick. The `deletes` above already removed every row the session held. Forget anything else kept per entity: entity IDs start again from the first, so an ID in a later frame names a new entity even when an entity before the reset had it. |

- `indexes`, `generations` and `rows` (for deletes: `indexes` and `generations`) must have equal
  lengths. If they do not, the frame is malformed: close the stream.
- Events precede deletes so that an event about an entity destroyed this tick is handled while its
  rows are still there. Replies come last so a command's effects are visible when it completes.
- Ticks increase from frame to frame, and the first is after the baseline's. A frame whose
  `tick` is not greater than the tick the client's state is as of breaks the protocol. Do not
  assume ticks are consecutive: a gap is not an error, and a client need not know why there is
  one. (A session of `pkg/cardinal/transport` gets a frame for every tick; the format does
  not promise it.)
- A row is deleted both when it is gone and when this session may no longer see it. An upsert for
  a row the client already holds may carry an unchanged value.

## Applying a `ReplyBatch`

For each `Reply` in `replies`, in order: complete the pending command with that `seq`, exactly as
for a reply of a frame. A reply whose `seq` no command is waiting under is ignored. A batch
changes no state and has no tick of its own: the client's state stays as of the tick it was.

- Each reply names, in `tick`, the tick that answered its command. The shard sends the batch
  after that tick's frame, so the command's effects are in the state the client holds when the
  reply completes it, unless a baseline has replaced that state since.
- A `ReplyBatch` between the parts of a baseline, like one before the first baseline, breaks the
  protocol.
- A client that does not read this member never completes a durable command: its reply is in no
  frame.

## Commands

A command is identified by its sender and its `seq`. The shard answers it with one `Reply`: in
the frame of the tick that ran it, in the next frame when the shard refused it without running
it, or, for a command the game declared durable, in a `ReplyBatch` once the tick that answered it
is in the shard's journal (see [Durable commands](#durable-commands)).

| `ReplyCode` | Number | Meaning |
|---|---|---|
| `OK` | 1 | Accepted. Its effects are in this frame; for a reply in a `ReplyBatch`, in the frame of the reply's `tick`. |
| `REJECTED` | 2 | The game rejected it. `message` is the game's text for the player. |
| `INTERNAL` | 3 | It failed inside the shard. `message` says nothing about why. |
| `UNHANDLED` | 4 | No system handled it this tick. |
| `FORBIDDEN` | 5 | This sender may not send it. |
| `UNKNOWN` | 6 | The shard has no command with this type ID. It did not run. |
| `MALFORMED` | 7 | The payload is not a valid encoding of the command, or `seq` is 0 or above 4294967295. It did not run. |
| `THROTTLED` | 8 | The sender is over its rate limit. It did not run, and its number is spent: send the command again later, under a new number. |
| `EXPIRED` | 9 | `seq` is older than the shard remembers of this sender. It did not run now, and whether it ran before is forgotten. |

A code the client does not know is a failure. The shard remembers the last 128 numbers of each
sender with their replies, or more: never fewer, which is what makes the window rule below
enough. A number it has seen never runs a second time: when a client repeats
one, the shard sends the reply again if the session it was repeated on cannot have received it.

A shard that keeps a journal remembers the numbers of the commands it ran for as long as it
remembers the ticks that ran them, so a restart does not make it forget them (see
[Reconnecting](#reconnecting)).

Such a shard does not wait for its journal before it sends a frame. A shard that is killed comes
back at the last tick its journal has, which can be lower than the last frame a client was sent.
What a client may then hold of a tick that is gone: its state, its events, and the replies to
commands that are not durable. What it never holds of such a tick: the reply to a durable
command. The baseline of the stream it opens next replaces the state. See
[What a restart takes back](#what-a-restart-takes-back).

### Durable commands

A game declares, per command type, whether the command is durable. The mark is the shard's own:
it is not in `cardinal.lock`, no message carries it, and a client needs to know nothing of it
but where the reply arrives.

- **The rule.** Every reply that a tick gave to a durable command waits until that tick is in
  the shard's journal, as safely as the journal is set up to keep it, and then travels in a
  `ReplyBatch`. It is in no `TickFrame`. A tick gives a reply to every command it was handed:
  `OK`, `REJECTED`, `UNHANDLED`, `FORBIDDEN`, and `INTERNAL` for every command of a tick that
  failed. All of them wait alike: each is the outcome the journal holds for the command.
- **What does not wait.** A reply the shard gives without handing the command to a tick
  (`MALFORMED`, `THROTTLED`, `EXPIRED`, and `UNKNOWN` for a type ID it does not have) travels in
  the next frame, whatever the command's type. No tick ran the command, no journal holds the
  refusal, and the client does not send the command again: there is nothing a restart could take
  back.
- **When.** The shard sends the batch as soon as its journal has the tick. A journal writes a
  tick's outcome with the next tick's record and syncs the two together, so a durable reply comes
  up to about one tick interval and one sync after the frame of its tick, and no later: the shard
  does not wait for a tick of its own to find out. It always follows the frame of its tick, and
  often the frames of later ticks. A shard with no journal sends it right after the frame.
- **State is not held.** The frame of the tick goes out at once, to everyone, the sender
  included: a client can see what its durable command did before the reply says so, and a
  restart can take that state back. The command then has no reply, and the client sends it
  again (see [Reconnecting](#reconnecting)): it runs once in the ticks the shard keeps.
- **A repeat follows the rule.** A durable command sent again on a new stream is answered from
  the shard's memory, in a `ReplyBatch`, and not before the tick that first answered it is in the
  journal.
- **The journal keeps the reply.** The shard's journal holds every reply to a durable command
  with the tick that gave it, and has it before the reply goes out. A shard that started again
  answers a repeat with that reply, the one the client was first given, and not with what its own
  build would answer: one that would answer otherwise, and is the same build as far as the shard
  can tell, refuses to start.
- **A stream that ends** takes the replies that waited for it with it. The client sends the
  commands again on its next stream and is answered then.
- **The window still counts.** A durable command is unanswered for as long as the journal takes.
  While it is the client's oldest unanswered command, the client may send 127 further numbers
  and then holds back (rule 2 below). With a disk that works that is never felt: the wait is
  about a tick. A shard whose disk hangs goes on sending frames and answering commands that are
  not durable, and answers no durable one until the disk is back.
- **A journal too far behind.** The shard bounds the replies it holds. When they fill the bound,
  it ends the streams that have a reply waiting with "unavailable" and drops what it held. Those
  clients open new streams and send the commands again. A stream with no durable command waiting
  is not ended.

**Rules for a client.**

1. **Number in order.** `seq` starts at 1 and counts up by 1. A number is never used for another
   command, until the shard says the numbers start over (see [Reconnecting](#reconnecting)).
   The last number is 4294967295. A client that gets there starts over by its own choice: it
   waits for its replies, then opens a new stream with the token field empty.
2. **Stay inside the window.** Never send a `seq` that is 128 or more above the `seq` of the
   oldest command that still has no reply. Counting the unanswered commands is not enough: it is
   the distance in numbers that matters, because that is what the shard remembers. A client at
   the limit holds the new command back, or refuses it to its application, until the oldest is
   answered. A client that keeps this rule never gets `EXPIRED`.
3. **Tell replies apart by `seq`.** Replies come in the shard's order, not the client's. A
   command that was sent on two streams can be answered on both: the first reply completes it and
   the second, which nobody waits for, is ignored.
4. **One outcome per command.** Every command a client has sent ends in exactly one outcome: a
   `Reply`, or the client's own verdict that none will come (a new stream epoch, a new sequence
   space, a refused or broken stream, a session replaced by a newer one, or the application
   giving up). The client reports each of its own verdicts apart from a reply code: they never
   travel.

## Reconnecting

A stream ends when the network fails, when the shard stops or finds the client too far behind,
or when the client closes it. The client keeps its state and the commands that wait for a reply,
and opens a new stream whose `ClientHello` carries the `stream_epoch` and the `reconnect_token`
of the last accepted `ServerHello`. (A stream the shard refused, or ended for what the client
did, is not followed by a new one just like that: see [How a stream ends](#how-a-stream-ends).)
The new `ServerHello` decides what the client holds on to:

| `stream_epoch` | `reconnect_token` | State | Commands that wait | Next `seq` |
|---|---|---|---|---|
| equal | equal | kept until the baseline replaces it | sent again, oldest first, each under the `seq` it had | goes on |
| equal | different | kept until the baseline replaces it | failed: their outcome cannot be learnt | 1 |
| different | equal and not empty | dropped | sent again, oldest first, each under the `seq` it had | goes on |
| different | anything else | dropped | failed | 1 |

- **The token names a sequence space**: the numbering the shard counts one client instance's
  commands in. It is opaque bytes, compared for equality only, and belongs with the stream epoch
  it came with. An identity has one sequence space at a time.
- **A client that has just started** holds no token and sends the field with no bytes in it. A
  hello without the field is taken the same way. The shard then starts a new sequence space for
  the identity, so the client's `seq` can begin at 1 whatever an earlier instance sent. The space
  before is gone: its unanswered commands do not run, and a client still holding its token is
  told a different one when it comes back.
- **A token the shard no longer holds**, because it forgot an identity that had no session for a
  long time, or because another instance took the identity over, gets a new sequence space too.
- **A shard that started again.** A new stream epoch is another process of the shard: it stopped
  or was killed, and started from its journal. The client's state is dropped whatever the token,
  and the baseline that follows is the state the journal kept, which can be of a lower tick than
  the state the client dropped (see [What a restart takes back](#what-a-restart-takes-back)). The
  client holds on to its count and to its waiting commands across such a restart, and the shard
  goes on in the sequence space the token names, if its journal has that space: the hello tells
  the client the same token under the new epoch, and the third row applies. A sequence space is
  in the journal for certain once one of its commands ran in a tick the journal kept. Before that
  the space may be lost with the process: the client that comes back with its token is then told
  another, the fourth row applies, and none of the commands it fails has run in a tick that is
  still there. Either way the hello says which it is. A client whose token is empty is never told
  it under another epoch: a field with no bytes in it names no space.
- **Sending again.** When the token is the one the client held, in one of the two rows that say
  so, the shard still remembers the client's numbers. The client sends every waiting command
  again before any new one. The shard runs those it never ran and answers the others from memory,
  so each still runs at most once. The window rule above is what makes this safe.
- **What a repeat is answered with.** The reply the command was first given: its code and its
  message, in a frame of a later tick, whether the shard has started again since or not. A
  command of a tick that failed was answered `INTERNAL`, and is answered `INTERNAL` again: it is
  not run a second time. The codes the shard gives without running a command (`UNKNOWN`,
  `MALFORMED`, `THROTTLED`) are in no journal. After a restart the shard has forgotten that it
  gave one, and a repeat of such a command is judged as if it were new: it may run, for the first
  time.
- **A reply to a durable command** is sent again like any other, in a `ReplyBatch`: see
  [Durable commands](#durable-commands).
- **A session replaced by a newer one.** An identity has one session. A newer session of the
  same identity ends the older stream with the RPC status "aborted", after a `Goodbye` whose
  reason is `REPLACED` to a client that answers one. A client whose stream ends that way fails
  its waiting commands and **must not open a new stream by itself**: two instances that both
  reconnected would replace each other for ever. It may connect again when its user asks. What a
  client may do after any other end is in the table under [How a stream ends](#how-a-stream-ends).
- **A shard from before the token** sends none; no token on two streams running is the same
  sequence space.
- **The unary fallback.** `SessionService.Send` carries commands for a session opened with
  `Subscribe`, and finds the session by the caller's identity. Its request names the
  `reconnect_token` of the session the commands are numbered for, and the shard refuses the
  request ("failed precondition") when the identity's session counts in another space.

### What a restart takes back

A shard that is killed loses the ticks its journal did not have yet: the last tick or two with a
disk that works, and as many as ran while a disk hung. It starts again at the last tick
the journal has, under a new stream epoch.

| Of a tick that was lost, a client may hold | What becomes of it |
|---|---|
| State and events | Dropped with the stream epoch. The next baseline is the state the journal kept, and its `tick` can be lower than the tick the client's state was of. |
| A reply to a command that is not durable | **A lost acknowledgement.** The client was told the outcome, `OK` included, and the command is in no tick the shard still has. The client does not send it again: it has its answer. A game for which that is not good enough declares the command durable. |
| A reply to a durable command | Never. The shard sends it only once the journal has the tick. |
| No reply yet | The client sends the command again (third row of the table above) and it runs, once. |

- **Nothing runs twice.** A number the shard's journal has seen never runs again. A number the
  journal lost is, to the shard, a number it has never seen: whether it runs is decided by
  whether its client sends it again, and a client sends again only what it has no reply to.
- **The hole.** A client that was answered for number N from a lost tick goes on with N+1. The
  shard's memory of the sequence space ends below N, so its numbers skip one. That is allowed:
  the shard remembers numbers, not a count, and takes any number it has not seen that is not
  below its window. The client's unanswered commands are within 127 of each other (rule 2 under
  [Commands](#commands)) and are sent again before any new one, so none of them is below the
  window either.
- **A sequence space the journal never saw.** A space is in the journal once one of its commands
  ran in a tick the journal kept. A client whose space was started after the last such tick is
  told another token after the restart (fourth row): it fails its unanswered commands, none of
  which ran in a tick that is still there, and counts from 1. What it loses beyond that are the
  acknowledgements of the commands of the lost ticks, as above. A client that holds a reply to a
  durable command is never in this case: that reply was sent only when the journal had the tick,
  and with the tick the space.

## How a stream ends

A stream ends with the status of the RPC that carried it, and the status says what the client
may do next. A session the shard ends after it accepted it is told why before the status, in a
`Goodbye` (see [The goodbye](#the-goodbye)), which then says it instead. A client that opens a
new stream after an end that will only repeat itself keeps a player waiting for a session that
never comes, and keeps the shard refusing it.

| The stream ends with | Because | A new stream |
|---|---|---|
| a `ServerHello` whose `status` is not `OK` | The shard refused the handshake. `UPDATE_REQUIRED`: the client cannot be served, being of another protocol epoch, without a `schema_hash`, or of a lock that is neither the shard's nor an ancestor of it (step 2 above). | Not until the client has changed: it is refused again as it is. Its waiting commands fail. |
| "unauthenticated" | The shard cannot name the caller: it sent no credentials, or ones the shard does not take. | Not with the same credentials. The client keeps its state and its waiting commands for the stream it opens with new ones. |
| "invalid argument" | The stream did not begin with a `ClientHello`, or the request is not a valid one. | No: the same request is refused again. |
| "resource exhausted" | The client sent more than the shard takes: more of its commands waited for a tick than the shard holds for one session, or a message was larger than the shard reads (a megabyte by default). | Not by itself: the client would do it again. |
| "permission denied", "failed precondition", "not found", "unimplemented" | What answers at the address will not serve this caller a session: another service, a shard that does not speak this protocol, an authenticator that knows the caller and does not let it in. | No. |
| "aborted" | A newer session of the same identity replaced this one. | Not by itself, only when the user asks (see [Reconnecting](#reconnecting)). Its waiting commands fail. |
| "unavailable" | The client fell too far behind, the shard's journal did, or the shard is stopping. | At once. |
| any other status, or none | The network failed, a deadline passed, or the client closed the stream. | Yes. |

- **A refusal is final for the call, not for the player.** A game shows it, or acts on it: it
  asks for a new token after "unauthenticated", and for an update after `UPDATE_REQUIRED`.
- **The shard refuses a caller at the start of its stream** in the first three ways, or with
  "resource exhausted" for a hello larger than it reads, and gives it no session. It writes the refusal when the client's request has arrived:
  the whole request of an RPC that takes one message, and the `ClientHello` of a stream that the
  client goes on sending on. A client therefore sends nothing but its hello before the
  `ServerHello` (the stream's table above), and what it gets back is the refusal, not the end of
  a stream that the shard closed under it.
- **`SessionService.Send` ends with the same statuses**, and they mean the same, with one
  exception: "failed precondition" from `Send` says that the caller has no session open, or one
  that counts in another sequence space. The session's stream is then ending or has ended, and
  its own status says what the client may do.

### The goodbye

The status is the last thing on a stream, and a client can lose it: over HTTP/2, a shard that
ends a stream while the client is still sending ends it with `RST_STREAM(NO_ERROR)` behind the
status, and answers what the client had on its way with `RST_STREAM(STREAM_CLOSED)`. A client
whose HTTP stack reports that reset before the status it had already received (.NET's does, now
and then) takes the end for a broken connection, and comes back by itself: a replaced session
then replaces the session that replaced it, and a flooding one floods again. So a shard that ends
an established session (after an accepted `ServerHello`) says why first, in a `Goodbye`, the last
message of the stream:

| Why the shard ends the session | `Goodbye.reason` | The status after it | A new stream | Its waiting commands |
|---|---|---|---|---|
| A newer session of the same identity replaced it. | `REPLACED` | "aborted" | Not by itself, only when the user asks. | Fail. |
| More of its commands waited for a tick than the shard holds for one session, or it sent a message larger than the shard reads. | `FLOODED` | "resource exhausted" | Not by itself. | Wait for the stream the application opens. |
| The client did not read the stream fast enough. | `LAGGED` | "unavailable" | At once. | Wait for the next stream. |
| The shard's journal fell behind, and the replies to the session's durable commands that waited for it could not be kept. | `STALLED` | "unavailable" | At once. | Wait for the next stream. |
| The shard is stopping. | `STOPPING` | "unavailable" | At once. | Wait for the next stream. |
| A reason the client does not know, or `UNSPECIFIED`. | any other | any | Not by itself. | Wait for the stream the application opens. |

- **The goodbye is the verdict.** A client that has read a `Goodbye` has ended the stream, by the
  goodbye's reason, whatever its transport reports afterwards: the status, a reset of the stream,
  or nothing at all. It applies nothing that comes after the goodbye. The status after it says
  the same, as the table shows.
- **A client must answer a goodbye.** When it reads one it stops sending on the stream at once
  and, on a stream it sends on (`Open`), closes its half of it, after the message it may be
  writing. Commands it had not sent yet are dealt with as its waiting commands are, in the table
  above. A client that does not close its half gets the status only when the shard's wait below
  is over, and then the stream as the shard ends it: whatever the client still sends after that
  meets a closed stream, and the reset that answers it can come ahead of the status again, as
  described at the top of this section.
- **A client that has stopped reading,** because what it holds for the game is full, reads the
  goodbye, and answers it, once it reads again: the shard's wait below may run out first. A client
  that gives such a stream up as too far behind drops what it had not applied, a goodbye among
  it, and has ended the stream as one that fell behind ("unavailable": a new stream at once),
  except after a `REPLACED` goodbye its transport had read: a replaced session does not come back
  by itself, whether the game saw the goodbye or not.
- **The shard, once it has said goodbye,** sends nothing more, and ends nothing, until the client
  has closed its half of the stream or a few seconds have passed (a shard option, five by
  default; no longer than the shard's teardown grace, a second by default, when the session
  ended with frames the shard had not yet written, since such a client may have stopped
  reading, or when the shard is stopping, since a client told `STOPPING` comes back at once
  either way). Until then everything the client sends arrives on a stream that is open, so no HTTP
  stack has a reset to report ahead of the goodbye; then the shard ends the stream with the
  status, and a stream whose two halves have ended is closed, not reset. The session itself is
  over when the goodbye is sent: what arrives after it is read and dropped, never runs and is
  never answered.
- **A stream that is not waited for** is ended at once after its goodbye, with the status: one
  the shard has no room to wait for (it waits for a bounded number of streams in all, and for
  one per identity: a stream of an identity that comes to wait ends the one it had waiting); one
  whose client sends more from the session's end on than the shard reads and drops (a megabyte,
  the window an HTTP/2 stream starts with, after the rest of a message the client may be in the
  middle of, counted as the bytes arrive); and the streams that still wait when a stopping shard
  runs out of time. Such a client may still read the goodbye first, but nothing promises it.
- **`SessionService.Subscribe`** carries no client half to wait for: the shard says goodbye and
  ends the stream at once. The goodbye is still the verdict for the client, and a `Send` that
  fails because the session is over says less than the goodbye on its way does.
- **The reason is not for parsing**, and neither is `Goodbye.message`: the reason says what the
  client does, and the message is the shard's words for a log.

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

`ServerHello` field 7 is reserved for per-table replication settings (sync rate). A reconnecting
client gets a new baseline today, whatever token it holds: the token carries commands across
streams, not state.

## Changes since the freeze

Clarifications that changed no meaning: the `[N]byte` length rule, the row for a registered type
that is not a struct, the UTF-8 and nesting-depth rejections, and the paragraph on the emitted
`.proto` file.

A correction to the epoch rule: it said that schemas inside an epoch differ by additions only,
which holds along one line of descent but not between sibling locks. Nothing on the wire changed;
the lock gained its history, and the rule now says what tells a sibling's client apart.

Ratified from what the golden corpus (`clients/golden`) pinned when the first client was written,
none of which this page said before: an unknown member of `ServerMessage` and a `type_id` of
another kind than its section are skipped; a skipped table entry must still be well formed; ticks
need not be consecutive, and a frame must be after the state it applies to; the parts of a
baseline are of one tick, and a baseline may come in the middle of a stream; a row key with
generation 0 is malformed; the order of messages on a stream; and what a client does on a
protocol error.

Additions for commands across streams, each of which an older peer skips or never sees:

- `REPLY_CODE_THROTTLED` (8), for a command from a sender over its rate limit, which used to be
  answered `REJECTED` as if the game had refused it.
- `REPLY_CODE_EXPIRED` (9), for a command whose `seq` is older than the shard remembers, which
  used to get no reply at all.
- `ClientHello.reconnect_token` (field 4, with presence) and `ServerHello.reconnect_token`
  (field 8), and `SendRequest.reconnect_token` (field 2) in `session.proto`. Before them a client
  that started again with `seq` 1 under an identity the shard remembered was answered with the
  replies of its predecessor's commands, or not at all.
- The rules for a client under [Commands](#commands) and [Reconnecting](#reconnecting): the
  window of 128, replies told apart by `seq`, commands sent again after a reconnect, and no
  reconnect by itself after "aborted".

Additions for commands across a restart of the shard:

- The third row of the table under [Reconnecting](#reconnecting), which used to be one row with
  the fourth: a new stream epoch failed every waiting command, although the shard's journal may
  have kept the ticks that ran them.
- A shard that keeps a journal remembers its senders' numbers and replies across a restart, and
  sends a frame only once its tick is in the journal. Before, a client could hold a reply, or
  state, of a tick that a restart then took back, and a command sent again after a restart ran
  again.
- `seq` above 4294967295 is answered `MALFORMED`, where any number but 0 used to be taken. The
  field is the `uint64` it was; the shard keeps the sequence space in the half of its own record
  of a command's number that this frees.
- A `reconnect_token` is 12 bytes where it was 8. It was and is opaque: a client compares it and
  sends it back, and reads nothing in it.

Additions for durable commands, which change what the paragraph before says of frames:

- `ServerMessage.replies` (member 4), the message `ReplyBatch`, and `Reply.tick` (field 4): the
  carrier of the replies to commands a game declares durable, and the section
  [Durable commands](#durable-commands). A client reads the member, or its durable commands are
  never completed. No client had shipped when it was added, so none is kept working without it:
  a durable reply is not also put in a frame.
- A shard no longer waits for its journal before it sends a frame. Only the replies to durable
  commands wait. A client can therefore again hold state, events and replies to commands that
  are not durable of a tick that a restart takes back, and the baseline after a restart can be
  of a lower tick than the client's state:
  [What a restart takes back](#what-a-restart-takes-back). What the journal remembers of the
  senders' numbers is unchanged: a command still never runs twice.

Ratified for callers the shard refuses, with no message changed:

- The table under [How a stream ends](#how-a-stream-ends). This page used to say that every end
  of a stream but "aborted" may be followed by a new stream at once, which is not so for a caller
  the shard refuses: it is refused again, for as long as it comes back.
- A shard writes the refusal of a caller it cannot name when the caller's request has arrived,
  not when its headers have. Before, the refusal could reach a client as a reset of its stream
  (over HTTP/2, the client's hello met a stream the shard had already ended), which a client
  took for a broken connection and tried again.

Additions for the end of a session the shard chooses:

- `ServerMessage.goodbye` (member 5), the message `Goodbye` and the enum `GoodbyeReason`, with
  the rules under [The goodbye](#the-goodbye). Before them, over HTTP/2, a .NET client could read
  a replaced or flooding session's end as a broken connection, and came back. No client had
  shipped when they were added, so none is kept working without them: every client is sent the
  goodbye, and must answer it.
- Each reason means what the status after it always meant, with one addition: a reason a client
  does not know is an end after which it does not come back by itself, whatever the status says.
  A client that reads both acts on the goodbye.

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
