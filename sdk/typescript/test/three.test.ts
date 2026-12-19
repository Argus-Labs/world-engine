import assert from "node:assert/strict";
import test from "node:test";
import { Group, Scene, Vector3 } from "three";
import { bindTable, PositionCorrection } from "@argus-labs/world/three";
import {
  HELLO_OK,
  MsgPackWriter,
  SERVER_FRAME_BASELINE,
  SERVER_FRAME_HELLO,
  SERVER_FRAME_TICK,
  ShardSession,
  type Codec,
  type SchemaDescriptor,
  type Transport,
  type TransportHandlers,
} from "@argus-labs/world";

interface Row {
  seq: bigint;
}

const codecU64: Codec<bigint> = {
  read: (r) => r.readUint64(),
  write: (w, v) => w.writeUint64(v),
};

const codecRow: Codec<Row> = {
  read: (r) => {
    const len = r.readArrayHeader();
    const seq = len > 0 ? r.readUint64() : 0n;
    for (let i = 1; i < len; i++) r.skip();
    return { seq };
  },
  write: (w, v) => {
    w.writeArrayHeader(1);
    w.writeUint64(v.seq);
  },
};

const SCHEMA: SchemaDescriptor = {
  protocolVersion: 4,
  schemaHash: "three-test",
  schemaRevision: 1n,
  acceptedHashes: [],
};

const key = 0xffffffff00000001n;

class FakeTransport implements Transport {
  handlers?: TransportHandlers;
  connect(_url: string, handlers: TransportHandlers) {
    this.handlers = handlers;
  }
  send() {}
  close() {}
}

function encodeRows(rows: ReadonlyArray<readonly [bigint, bigint]>): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(rows.length);
  for (const [id, seq] of rows) {
    w.writeArrayHeader(2);
    w.writeUint64(id);
    codecRow.write(w, { seq });
  }
  return w.toUint8Array();
}

function encodeKeys(keys: readonly bigint[]): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(keys.length);
  for (const id of keys) w.writeUint64(id);
  return w.toUint8Array();
}

function encodeHello(tickRate = 20): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(2);
  w.writeUint(SERVER_FRAME_HELLO);
  w.writeArrayHeader(6);
  w.writeUint(HELLO_OK);
  w.writeString(SCHEMA.schemaHash);
  w.writeUint64(1n);
  w.writeUint(tickRate);
  w.writeString("s-1");
  w.writeString("");
  return w.toUint8Array();
}

function encodeBaseline(
  tick: bigint,
  maps: ReadonlyArray<readonly [number, Uint8Array]>,
  reset = false,
): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(2);
  w.writeUint(SERVER_FRAME_BASELINE);
  w.writeArrayHeader(5);
  w.writeUint64(tick);
  w.writeBool(reset);
  w.writeArrayHeader(maps.length);
  for (const [tid, bytes] of maps) {
    w.writeArrayHeader(2);
    w.writeUint(tid);
    w.writeBytes(bytes);
  }
  w.writeArrayHeader(0);
  w.writeArrayHeader(0);
  return w.toUint8Array();
}

function encodeTick(opts: {
  tick: bigint;
  reset?: boolean;
  upserts?: ReadonlyArray<readonly [number, Uint8Array]>;
  deletes?: ReadonlyArray<readonly [number, Uint8Array]>;
}): Uint8Array {
  const sw = new MsgPackWriter();
  sw.writeArrayHeader(4);
  const upserts = opts.upserts ?? [];
  sw.writeArrayHeader(upserts.length);
  for (const [tid, bytes] of upserts) {
    sw.writeArrayHeader(2);
    sw.writeUint(tid);
    sw.writeBytes(bytes);
  }
  const deletes = opts.deletes ?? [];
  sw.writeArrayHeader(deletes.length);
  for (const [tid, bytes] of deletes) {
    sw.writeArrayHeader(2);
    sw.writeUint(tid);
    sw.writeBytes(bytes);
  }
  sw.writeArrayHeader(0);
  sw.writeArrayHeader(0);

  const w = new MsgPackWriter();
  w.writeArrayHeader(2);
  w.writeUint(SERVER_FRAME_TICK);
  w.writeArrayHeader(4);
  w.writeUint64(opts.tick);
  w.writeBool(opts.reset ?? false);
  w.writeBytes(sw.toUint8Array());
  w.writeBytes(new Uint8Array(0));
  return w.toUint8Array();
}

const flush = () => new Promise<void>((resolve) => setTimeout(resolve, 10));

async function setup() {
  let now = 0;
  const transport = new FakeTransport();
  const session = new ShardSession({ url: "ws://test", transport, now: () => now }, SCHEMA);
  const table = session.map<bigint, Row>(1, "game.Pos", codecU64, codecRow);
  const owner = session.map<bigint, Row>(2, "game.Owner", codecU64, codecRow);
  session.start();
  transport.handlers?.onOpen();
  transport.handlers?.onMessage(encodeHello(20));
  transport.handlers?.onMessage(
    encodeBaseline(0n, [
      [
        1,
        encodeRows([
          [key, 1n],
          [key + 1n, 2n],
        ]),
      ],
    ]),
  );
  await session.ready;

  return {
    session,
    table,
    owner,
    scene: new Scene(),
    advance: (ms: number) => {
      now += ms;
    },
    sendBaseline: async (
      tick: bigint,
      maps: ReadonlyArray<readonly [number, Uint8Array]>,
      reset = false,
    ) => {
      transport.handlers?.onMessage(encodeBaseline(tick, maps, reset));
      await flush();
    },
    sendTick: async (opts: Parameters<typeof encodeTick>[0]) => {
      transport.handlers?.onMessage(encodeTick(opts));
      await flush();
    },
  };
}

test("a Three.js scene tracks full IDs, coalesces dirty rows and interpolates at render time", async () => {
  const { session, table, scene, advance, sendTick } = await setup();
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

  await sendTick({
    tick: 1n,
    upserts: [
      [
        1,
        encodeRows([
          [key, 3n],
          [key, 5n],
        ]),
      ],
    ],
  });
  advance(25);
  views.render();
  assert.equal(views.get(key), original);
  assert.equal(original.position.x, 3);
  advance(25);
  views.render();
  assert.equal(original.position.x, 5);
  assert.deepEqual(updated, [1n, 2n, 5n]);

  await sendTick({ tick: 2n, deletes: [[1, encodeKeys([key])]] });
  views.render();
  assert.deepEqual(released, [key]);
  assert.equal(views.get(key), undefined);
  assert.equal(views.size, 1);

  views.dispose();
  views.dispose();
  assert.deepEqual(released, [key, key + 1n]);

  await sendTick({ tick: 3n, upserts: [[1, encodeRows([[key + 2n, 4n]])]] });
  views.render();
  assert.equal(scene.children.length, 0);
  session.close();
});

test("baselines update in place while resets invalidate reused IDs", async () => {
  const { session, table, scene, sendBaseline, sendTick } = await setup();
  const views = bindTable(table, scene, { create: () => new Group() });
  const original = views.get(key);

  await sendBaseline(2n, [[1, encodeRows([[key, 9n]])]]);
  views.render();
  assert.equal(views.get(key), original);
  assert.equal(views.size, 1);

  await sendTick({ tick: 3n, reset: true });
  await sendTick({ tick: 4n, upserts: [[1, encodeRows([[key, 1n]])]] });
  views.render();
  const replacement = views.get(key);
  assert.ok(replacement);
  assert.notEqual(original, replacement);

  await sendBaseline(0n, [[1, encodeRows([[key, 5n]])]], true);
  views.render();
  assert.notEqual(views.get(key), replacement);
  assert.equal(scene.children.length, 1);
  views.dispose();
  session.close();
});

test("a failing scene callback detaches its objects without interrupting replication", async () => {
  const { session, table, scene, sendTick } = await setup();
  const views = bindTable(table, scene, {
    create: () => new Group(),
    update: (_, row) => {
      if (row.seq === 4n) throw new Error("bad view");
    },
  });
  await sendTick({ tick: 1n, upserts: [[1, encodeRows([[key, 4n]])]] });
  assert.throws(() => views.render(), /bad view/);
  assert.equal(scene.children.length, 0);
  assert.equal(table.size, 2);
  session.close();
});

test("delayed motion spans sparse ticks, snaps teleports and discards old baselines", async () => {
  const { session, table, scene, advance, sendBaseline, sendTick } = await setup();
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
  await sendTick({ tick: 4n, upserts: [[1, encodeRows([[key, 5n]])]] });
  advance(25);
  assert.equal(position(), 1.5);
  advance(75);
  assert.equal(position(), 3);
  await sendTick({ tick: 5n });
  assert.equal(position(), 3);
  await sendTick({ tick: 8n, upserts: [[1, encodeRows([[key, 9n]])]] });
  advance(50);
  assert.equal(position(), 6);
  views.snap(key);
  assert.equal(position(), 9);
  await sendBaseline(1n, [[1, encodeRows([[key, 42n]])]]);
  assert.equal(position(), 42);
  await sendTick({ tick: 2n, deletes: [[1, encodeKeys([key])]] });
  await sendTick({ tick: 3n, upserts: [[1, encodeRows([[key, 10n]])]] });
  assert.equal(position(), 10);
  views.dispose();
  session.close();
});

test("owner markers switch prediction and interpolation without respawning the view", async () => {
  const { session, table, owner, scene, advance, sendTick } = await setup();
  const changes: boolean[] = [];
  const positions: number[] = [];
  const views = bindTable(table, scene, {
    owner,
    create: () => new Group(),
    ownership: (_, mine, id) => {
      if (id === key) changes.push(mine);
    },
    interpolate: (_, sample, id) => {
      if (id === key) positions.push(Number(sample.current.seq));
    },
  });
  const original = views.get(key);
  await sendTick({
    tick: 1n,
    upserts: [
      [2, encodeRows([[key, 2n]])],
      [1, encodeRows([[key, 3n]])],
    ],
  });
  views.render();
  assert.equal(views.isOwner(key), true);
  assert.deepEqual(positions, [1]);
  advance(50);
  await sendTick({ tick: 2n, deletes: [[2, encodeKeys([key])]] });
  views.render();
  assert.equal(views.isOwner(key), false);
  assert.equal(views.get(key), original);
  assert.deepEqual(positions, [1, 3]);
  assert.deepEqual(changes, [false, true, false]);
  views.dispose();
  session.close();
});

test("automatic buffering follows source spacing and never moves backward as jitter grows", async () => {
  const { session, table, scene, advance, sendTick } = await setup();
  const views = bindTable(table, scene, {
    create: () => new Group(),
    interpolate: (v, { previous, current, alpha }) => {
      v.position.x = Number(previous.seq) + Number(current.seq - previous.seq) * alpha;
    },
  });
  advance(200);
  await sendTick({ tick: 4n, upserts: [[1, encodeRows([[key, 5n]])]] });
  advance(75);
  views.render();
  assert.equal(views.get(key)?.position.x, 2.5);
  assert.equal(session.clock.jitterTicks, 0);
  advance(350);
  await sendTick({ tick: 8n, upserts: [[1, encodeRows([[key, 9n]])]] });
  views.render();
  assert.equal(session.clock.jitterTicks, 1);
  assert.equal(views.get(key)?.position.x, 4);
  views.dispose();
  session.close();
});

test("correction is bounded and frame independent, and a teleport clears the offset", () => {
  const correction = new PositionCorrection();
  const pose = new Vector3(10, 0, 0);
  correction.preserve(new Vector3(4, 0, 0), pose, 2);
  assert.equal(correction.apply(pose.clone(), 0).x, 8);
  correction.apply(pose.clone(), 0.03);
  assert.equal(correction.apply(pose.clone(), 0.03).x, 9);
  correction.clear();
  assert.equal(correction.apply(pose.clone(), 0).x, 10);
  assert.equal(pose.x, 10);
});
