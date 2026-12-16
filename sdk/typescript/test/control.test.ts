import assert from "node:assert/strict";
import test from "node:test";
import { create, toBinary } from "@bufbuild/protobuf";
import { control } from "../src/control.js";
import { Mirror } from "../src/mirror.js";
import {
  BaselineSchema, CommandSchema, TickFrameSchema, file_worldengine_world_v2_frame as file, type Command,
} from "../src/proto/worldengine/world/v2/frame_pb.js";

test("controlled entities replay against complete snapshots and rebase on link or actor changes", async () => {
  const mirror = new Mirror(file);
  mirror.tickRate = 20;
  const state = mirror.table<Command>(1, file.messages.indexOf(CommandSchema));
  const owner = mirror.table<Command>(2, file.messages.indexOf(CommandSchema));
  let online = true;
  const link = {
    get baselineId() { return mirror.baselineId; },
    get worldId() { return mirror.worldId; },
    get tickRate() { return mirror.tickRate; },
    get online() { return online; },
  };
  const row = (typeId: number, seq: bigint) => ({
    typeId, indexes: [0], generations: [1], rows: [toBinary(CommandSchema, create(CommandSchema, { seq }))],
  });
  const sent: number[] = [];
  const corrections: bigint[] = [];
  const driver = control(link, {
    state, owner, through: cursor => Number(cursor.seq),
    simulate: (pose, input: bigint) => ({ ...pose, seq: pose.seq + input }),
    send: async (first, batch) => { sent.push(first + batch.length - 1); },
    corrected: (_before, after) => corrections.push(after.seq),
  });
  assert.equal(driver.advance(0, 1n), undefined);
  mirror.baseline(create(BaselineSchema, { tables: [row(1, 100n), row(2, 10n)] }));
  assert.equal(driver.advance(.1, 3n)?.seq, 106n);
  assert.equal(driver.pending, 2);
  mirror.frame(create(TickFrameSchema, { tick: 1n, upserts: [row(2,11n),row(1,101n)] }), () => {});
  assert.equal(driver.advance(.05, 0n)?.seq, 104n);
  assert.deepEqual(corrections, [104n]);
  online = false;
  assert.equal(driver.advance(1, 3n)?.seq, 104n);
  mirror.baseline(create(BaselineSchema, { tables: [row(1, 90n), row(2, 8n)] }));
  online = true;
  assert.equal(driver.advance(.05, 1n)?.seq, 91n);
  assert.equal(driver.pending, 1);
  mirror.beginStream(true);
  mirror.baseline(create(BaselineSchema, { tables: [row(1, 1n), row(2, 0n)] }));
  assert.equal(driver.advance(.05, 2n)?.seq, 3n);
  assert.deepEqual(sent, [12,13,14,1]);
  await Promise.resolve();
  driver.advance(.2);
  assert.deepEqual(sent, [12,13,14,1,1]);
  mirror.frame(create(TickFrameSchema, { tick: 1n, upserts: [row(2,1n),row(1,3n)] }), () => {});
  driver.advance(.3);
  assert.equal(driver.pending, 0);
  assert.equal(sent.length, 5);
  assert.throws(() => driver.advance(Infinity, 1n), RangeError);
});
