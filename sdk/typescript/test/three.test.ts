import assert from "node:assert/strict";
import test from "node:test";
import { Group, Scene } from "three";
import { bindTable } from "@argus-labs/world/three";
import { create, toBinary } from "@bufbuild/protobuf";
import {
  BaselineSchema,
  CommandSchema,
  file_worldengine_world_v2_frame as file,
  TickFrameSchema,
  type Command,
} from "../src/proto/worldengine/world/v2/frame_pb.js";
import { Mirror } from "../src/mirror.js";

const key = 0xffffffff00000001n;
const batch = (generation: number, value: bigint) => ({
  typeId: 1,
  indexes: [0xffffffff],
  generations: [generation],
  rows: [toBinary(CommandSchema, create(CommandSchema, { seq: value }))],
});

function setup() {
  let now = 0;
  const mirror = new Mirror(file, () => now);
  mirror.tickRate = 20;
  const table = mirror.table<Command>(1, file.messages.indexOf(CommandSchema));
  mirror.baseline(create(BaselineSchema, { tables: [batch(1, 1n), batch(2, 2n)] }));
  return {
    mirror,
    table,
    scene: new Scene(),
    advance: (ms: number) => {
      now += ms;
    },
  };
}

test("a Three.js scene tracks full IDs, coalesces dirty rows and interpolates at render time", () => {
  const { mirror, table, scene, advance } = setup();
  const updated: bigint[] = [];
  const released: bigint[] = [];
  const views = bindTable(table, scene, {
    create: (id) => {
      const v = new Group();
      v.name = String(id);
      return v;
    },
    update: (_, row) => updated.push(row.seq),
    interpolate: (obj, { previous, current, alpha }) => {
      obj.position.x = Number(previous.seq) + alpha * Number(current.seq - previous.seq);
    },
    release: (obj, id) => {
      assert.equal(obj.parent, null);
      released.push(id);
    },
  });
  const original = views.get(key);
  assert.ok(original);
  assert.equal(original.name, String(key));
  assert.equal(scene.children.length, 2);
  assert.deepEqual(updated, [1n, 2n]);
  mirror.frame(create(TickFrameSchema, { tick: 1n, upserts: [batch(1, 3n), batch(1, 5n)] }), () => {});
  advance(25);
  views.render();
  assert.equal(views.get(key), original);
  assert.equal(original.position.x, 3);
  advance(25);
  views.render();
  assert.equal(original.position.x, 5);
  assert.deepEqual(updated, [1n, 2n, 5n]);
  mirror.frame(create(TickFrameSchema, { tick: 2n, deletes: [batch(1, 0n)] }), () => {});
  views.render();
  assert.deepEqual(released, [key]);
  assert.equal(views.get(key), undefined);
  assert.equal(views.size, 1);
  views.dispose();
  views.dispose();
  assert.deepEqual(released, [key, key + 1n]);
  mirror.frame(create(TickFrameSchema, { tick: 3n, upserts: [batch(3, 4n)] }), () => {});
  views.render();
  assert.equal(scene.children.length, 0);
});

test("partial snapshots stay hidden, resets and stream changes invalidate reused IDs", () => {
  const { mirror, table, scene } = setup();
  const views = bindTable(table, scene, { create: () => new Group() });
  const original = views.get(key);
  mirror.baseline(create(BaselineSchema, { tick: 2n, more: true }));
  views.render();
  assert.equal(views.size, 2);
  mirror.baseline(create(BaselineSchema, { tick: 2n, tables: [batch(1, 9n)] }));
  views.render();
  assert.equal(views.get(key), original);
  assert.equal(views.size, 1);
  mirror.frame(create(TickFrameSchema, { tick: 3n, reset: true, deletes: [batch(1, 0n)] }), () => {});
  mirror.frame(create(TickFrameSchema, { tick: 4n, upserts: [batch(1, 1n)] }), () => {});
  views.render();
  const replacement = views.get(key);
  assert.ok(replacement);
  assert.notEqual(original, replacement);
  mirror.beginStream(true);
  mirror.baseline(create(BaselineSchema, { tables: [batch(1, 5n)] }));
  views.render();
  assert.notEqual(views.get(key), replacement);
  assert.equal(scene.children.length, 1);
  views.dispose();
});

test("a failing scene callback detaches its objects without interrupting replication", () => {
  const { mirror, table, scene } = setup();
  const views = bindTable(table, scene, {
    create: () => new Group(),
    update: (_, row) => {
      if (row.seq === 4n) throw new Error("bad view");
    },
  });
  mirror.frame(create(TickFrameSchema, { tick: 1n, upserts: [batch(1, 4n)] }), () => {});
  assert.throws(() => views.render(), /bad view/);
  assert.equal(scene.children.length, 0);
  assert.equal(table.size, 2);
});

test("delayed motion spans sparse ticks, snaps teleports and discards old baselines", () => {
  const { mirror, table, scene, advance } = setup();
  const views = bindTable(table, scene, {
    create: () => new Group(),
    delayTicks: 4,
    interpolate: (view, { previous, current, alpha }) => {
      view.position.x = Number(previous.seq) + Number(current.seq - previous.seq) * alpha;
    },
  });
  const position = () => {
    views.render();
    return views.get(key)?.position.x;
  };
  mirror.frame(create(TickFrameSchema, { tick: 4n, upserts: [batch(1, 5n)] }), () => {});
  advance(25);
  assert.equal(position(), 1.5);
  advance(75);
  assert.equal(position(), 3);
  mirror.frame(create(TickFrameSchema, { tick: 5n }), () => {});
  assert.equal(position(), 3);
  mirror.frame(create(TickFrameSchema, { tick: 8n, upserts: [batch(1, 9n)] }), () => {});
  advance(50);
  assert.equal(position(), 6);
  views.snap(key);
  assert.equal(position(), 9);
  mirror.baseline(create(BaselineSchema, { tick: 1n, tables: [batch(1, 42n)] }));
  assert.equal(position(), 42);
  mirror.frame(create(TickFrameSchema, { tick: 2n, deletes: [batch(1, 0n)] }), () => {});
  mirror.frame(create(TickFrameSchema, { tick: 3n, upserts: [batch(1, 10n)] }), () => {});
  assert.equal(position(), 10);
  views.dispose();
});
