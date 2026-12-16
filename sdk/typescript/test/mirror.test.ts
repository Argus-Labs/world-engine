import assert from "node:assert/strict";
import test from "node:test";
import { create, toBinary } from "@bufbuild/protobuf";
import {
  BaselineSchema,
  CommandSchema,
  file_worldengine_world_v2_frame,
  TickFrameSchema,
  type Command,
} from "../src/proto/worldengine/world/v2/frame_pb.js";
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

test("watch publishes complete frames and samples interpolate within one tick", () => {
  let now = 0;
  const mirror = new Mirror(file, () => now);
  mirror.tickRate = 20;
  const rows = mirror.table<Command>(1, index);
  const history: (bigint | undefined)[] = [];
  const unwatch = rows.watch(() => history.push(rows.only()?.seq));
  mirror.baseline(create(BaselineSchema, { tick: 3n, tables: [table], more: true }));
  assert.deepEqual(history, []);
  mirror.baseline(create(BaselineSchema, { tick: 3n }));
  assert.equal(rows.sample()?.alpha, 1);
  const changed = { ...table, rows: [toBinary(CommandSchema, create(CommandSchema, { seq: 90n }))] };
  mirror.frame(create(TickFrameSchema, { tick: 4n, upserts: [table, changed] }), () => {});
  now = 25;
  assert.equal(rows.sample()?.alpha, 0.5);
  assert.equal(rows.sample()?.previous.seq, 42n);
  assert.equal(rows.sample()?.current.seq, 90n);
  now = 75;
  assert.equal(rows.sample()?.alpha, 1);
  mirror.frame(create(TickFrameSchema, { tick: 5n, deletes: [keys], reset: true }), () => {});
  assert.equal(rows.sample(), undefined);
  unwatch();
  mirror.baseline(create(BaselineSchema, { tick: 1n, tables: [table] }));
  assert.deepEqual(history, [42n, 90n, undefined]);
  assert.equal(rows.sample()?.alpha, 1);
  mirror.frame(create(TickFrameSchema, { tick: 2n, upserts: [{ ...table, indexes: [2] }] }), () => {});
  assert.throws(() => rows.only(), /one row/);
  assert.equal(rows.sample(0x200000007n)?.current.seq, 42n);
  mirror.baseline(create(BaselineSchema, { tick: 3n, more: true }));
  mirror.beginStream(true);
  assert.equal(rows.size, 0);
  assert.throws(() => mirror.frame(create(TickFrameSchema, { tick: 4n }), () => {}), /order/);
  mirror.baseline(create(BaselineSchema, { tick: 7n, tables: [changed] }));
  assert.equal(rows.only()?.seq, 90n);
});

test("invalid frame sections leave the previous tick, rows, events and replies untouched", () => {
  const mirror = new Mirror(file);
  const rows = mirror.table<Command>(1, index);
  const single = mirror.singleton<Command>(2, index);
  let calls = 0;
  const observe = () => {
    calls++;
  };
  mirror.event<Command>(3, index)(observe);
  mirror.baseline(
    create(BaselineSchema, { tick: 1n, tables: [table], singletons: [{ typeId: 2, value: row }] }),
  );
  rows.watch(observe);
  rows.sample();
  const invalid = Uint8Array.of(0x08, 0x80);
  const change = { ...table, rows: [new Uint8Array()] };
  const okEvent = { typeId: 3, payloads: [row] };
  const frame = {
    tick: 2n,
    upserts: [change],
    singletons: [{ typeId: 2, value: new Uint8Array() }],
    events: [okEvent],
    replies: [{ seq: 7n }],
  };
  for (const bad of [
    { upserts: [change, { ...table, rows: [invalid] }] },
    { singletons: [{ typeId: 2, value: invalid }] },
    { events: [okEvent, { typeId: 3, payloads: [invalid] }] },
    { deletes: [{ typeId: 100, indexes: [2], generations: [] }] },
  ]) {
    assert.throws(() => mirror.frame(create(TickFrameSchema, { ...frame, ...bad }), observe));
    assert.equal(mirror.tick, 1n);
    assert.equal(rows.only()?.seq, 42n);
    assert.equal(single().seq, 42n);
    assert.equal(calls, 0);
  }
  mirror.frame(create(TickFrameSchema, frame), observe);
  assert.equal(rows.sample()?.previous.seq, 42n);
  assert.equal(single().seq, 0n);
  assert.equal(calls, 3);
});

test("a torn replacement baseline and a reconnect cannot expose a partial table", () => {
  const mirror = new Mirror(file);
  const rows = mirror.table<Command>(1, index);
  mirror.baseline(create(BaselineSchema, { tick: 17n, tables: [table] }));
  let calls = 0;
  rows.watch(() => {
    calls++;
  });
  mirror.beginStream(false);
  assert.equal(rows.tick, 17n);
  assert.throws(() => mirror.frame(create(TickFrameSchema, { tick: 18n }), () => {}), /order/);
  mirror.baseline(create(BaselineSchema, { tick: 18n, more: true, tables: [{ ...table, indexes: [2] }] }));
  assert.throws(() =>
    mirror.baseline(
      create(BaselineSchema, {
        tick: 18n,
        tables: [{ ...table, rows: [Uint8Array.of(0x08, 0x80)] }],
      }),
    ),
  );
  assert.equal(calls, 0);
  assert.equal(rows.tick, 17n);
  assert.equal(rows.only()?.seq, 42n);
  mirror.beginStream(false);
  mirror.baseline(create(BaselineSchema, { tick: 19n }));
  assert.equal(rows.tick, 19n);
  assert.equal(rows.size, 0);
  assert.equal(calls, 1);
});

test("interpolation keeps only the first previous value for one tick", () => {
  const mirror = new Mirror(file, () => 0);
  mirror.tickRate = 20;
  const rows = mirror.table<Command>(1, index);
  const update = (seq: bigint) => ({
    ...table,
    rows: [toBinary(CommandSchema, create(CommandSchema, { seq }))],
  });
  const frame = (tick: bigint, ...upserts: (typeof table)[]) =>
    mirror.frame(create(TickFrameSchema, { tick, upserts }), () => {});

  mirror.baseline(create(BaselineSchema, { tick: 1n, tables: [table] }));
  rows.sample();
  frame(2n, update(5n), update(6n));
  assert.equal(rows.sample()?.previous.seq, 42n);
  assert.equal(rows.sample()?.current.seq, 6n);
  frame(3n);
  assert.equal(rows.sample()?.previous.seq, 6n);
  assert.equal(rows.sample()?.alpha, 1);
  frame(4n, update(7n));
  assert.equal(rows.sample()?.previous.seq, 6n);
  mirror.frame(create(TickFrameSchema, { tick: 5n, upserts: [update(8n)], deletes: [keys] }), () => {});
  frame(6n, update(9n));
  assert.equal(rows.sample()?.previous.seq, 9n);
  frame(7n, update(10n));
  mirror.baseline(create(BaselineSchema, { tick: 8n, tables: [table] }));
  assert.equal(rows.sample()?.previous.seq, 42n);
  assert.equal(rows.sample()?.alpha, 1);
});

test("ordered feed merges event types, preserves ties and ignores resets and failed frames", () => {
  const mirror = new Mirror(file);
  const received: string[] = [];
  const feed = mirror.ordered<string>((text, bytes) => received.push(text + ":" + bytes));
  const first = mirror.event<Command>(1, index);
  const second = mirror.event<Command>(2, index);
  first(() => feed.enqueue(9, "late"));
  second(() => feed.enqueue(2, "first"));
  second(() => feed.enqueue(2, "second"));
  const events = [{ typeId: 1, payloads: [row] }, { typeId: 2, payloads: [row] }];
  const deliver = (tick: bigint, reset = false) =>
    mirror.frame(create(TickFrameSchema, { tick, reset, events }), () => {});
  assert.throws(() => feed.enqueue(1, "wrong frame"), /event delivery/);
  mirror.baseline(create(BaselineSchema));
  deliver(1n, true);
  const unsubscribe = second(() => { throw new Error("aborted"); });
  assert.throws(() => deliver(2n), /aborted/);
  unsubscribe();
  deliver(3n);
  feed.dispose();
  deliver(4n);
  assert.deepEqual(received, ["first:2", "second:2", "late:2"]);
});

test("the render clock tolerates skipped ticks, late frames and recovery to an earlier tick", () => {
  let time = 0;
  const mirror = new Mirror(file, () => time);
  const clock = mirror.networkClock;
  mirror.tickRate = 20;
  const start = 1n << 60n;
  const frame = (tick: bigint) => mirror.frame(create(TickFrameSchema, { tick }), () => {});
  mirror.baseline(create(BaselineSchema, { tick: start }));
  time = 200;
  frame(start + 4n);
  assert.equal(clock.jitterMs, 0);
  time = 500;
  const before = clock.estimatedTick;
  frame(start + 5n);
  assert.ok(clock.estimatedTick >= before);
  assert.ok(clock.jitterTicks > 0);
  time += 60_000;
  assert.equal(clock.estimatedTick, start + 10n);
  mirror.baseline(create(BaselineSchema, { tick: 3n }));
  assert.equal(clock.estimatedTick, 3n);
  assert.equal(clock.jitterTicks, 0);
});
