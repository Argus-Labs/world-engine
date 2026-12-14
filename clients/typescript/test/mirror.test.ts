import assert from "node:assert/strict";
import test from "node:test";
import { create, toBinary } from "@bufbuild/protobuf";
import {
  BaselineSchema,
  CommandSchema,
  file_worldengine_world_v2_frame,
  TickFrameSchema,
  type Command,
} from "@argus-labs/proto/worldengine/world/v2/frame_pb.js";
import { Mirror } from "../src/mirror.js";

// Reuse a v2 message as the game payload to exercise the same descriptor path as world gen.
const file = file_worldengine_world_v2_frame;
const index = file.messages.indexOf(CommandSchema);
const row = toBinary(CommandSchema, create(CommandSchema, { seq: 42n }));
const keys = { typeId: 1, indexes: [0xffffffff], generations: [7] };
const table = { ...keys, rows: [row] };

test("multipart baselines replace stable tables and reset singletons atomically", () => {
  const mirror = new Mirror(file);
  const rows = mirror.table<Command>(1, index);
  const value = mirror.singleton<Command>(2, index);
  mirror.baseline(
    create(BaselineSchema, { tick: 5n, tables: [table], singletons: [{ typeId: 2, value: row }] }),
  );
  assert.equal(rows.get(0xffffffff00000007n)?.seq, 42n);
  assert.equal(value().seq, 42n);
  mirror.baseline(create(BaselineSchema, { tick: 3n, more: true }));
  assert.equal(rows.size, 1);
  assert.equal(mirror.tick, 5n);
  mirror.baseline(create(BaselineSchema, { tick: 3n }));
  assert.equal(mirror.tick, 3n);
  assert.equal(rows.size, 0);
  assert.equal(value().seq, 0n);
});

test("events see upserts and replies see deletes", () => {
  const mirror = new Mirror(file);
  const rows = mirror.table<Command>(1, index);
  const seen: string[] = [];
  const onEvent = mirror.event<Command>(2, index);
  onEvent((value) => seen.push("event " + value.seq + " " + rows.size));
  mirror.baseline(create(BaselineSchema, {}));
  mirror.frame(
    create(TickFrameSchema, {
      tick: 15n,
      upserts: [table],
      events: [{ typeId: 2, payloads: [row] }],
      deletes: [keys],
      replies: [{ seq: 7n }],
    }),
    (reply) => seen.push("reply " + reply.seq + " " + rows.size),
  );
  assert.deepEqual(seen, ["event 42 1", "reply 7 0"]);
});

test("malformed columns, generations, multipart ticks and stale frames fail", () => {
  const mirror = new Mirror(file);
  mirror.table<Command>(1, index);
  const apply = (tick: bigint, upserts: (typeof table)[] = []) =>
    mirror.frame(create(TickFrameSchema, { tick, upserts }), () => {});
  assert.throws(() => apply(1n), /order/);
  mirror.baseline(create(BaselineSchema, { tick: 1n }));
  assert.throws(() => apply(1n), /order/);
  assert.throws(() => apply(2n, [{ ...table, typeId: 99, rows: [] }]), /columns/);
  assert.throws(() => apply(3n, [{ ...table, generations: [0] }]), /generation/);
  mirror.baseline(create(BaselineSchema, { tick: 2n, more: true }));
  assert.throws(() => apply(4n), /order/);
  assert.throws(() => mirror.baseline(create(BaselineSchema, { tick: 3n })), /tick/);
});
