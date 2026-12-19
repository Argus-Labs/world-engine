import assert from "node:assert/strict";
import test from "node:test";
import {
  HELLO_OK,
  MsgPackWriter,
  SERVER_FRAME_BASELINE,
  SERVER_FRAME_HELLO,
  SERVER_FRAME_TICK,
  ShardSession,
  control,
  type Codec,
  type SchemaDescriptor,
  type Transport,
  type TransportHandlers,
} from "@argus-labs/world";

interface PoseRow {
  seq: bigint;
}

const codecU64: Codec<bigint> = {
  read: (r) => r.readUint64(),
  write: (w, v) => w.writeUint64(v),
};

const codecPose: Codec<PoseRow> = {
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
  schemaHash: "control-test",
  schemaRevision: 1n,
  acceptedHashes: [],
};

class FakeTransport implements Transport {
  handlers?: TransportHandlers;
  connect(_url: string, handlers: TransportHandlers) {
    this.handlers = handlers;
  }
  send() {}
  close() {}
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

function encodeSection(rows: ReadonlyArray<readonly [bigint, PoseRow]>): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(rows.length);
  for (const [k, v] of rows) {
    w.writeArrayHeader(2);
    codecU64.write(w, k);
    codecPose.write(w, v);
  }
  return w.toUint8Array();
}

function encodeBaseline(tick: bigint, maps: ReadonlyArray<readonly [number, Uint8Array]>, reset = false): Uint8Array {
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

function encodeTick(tick: bigint, upserts: ReadonlyArray<readonly [number, Uint8Array]>, reset = false): Uint8Array {
  const sw = new MsgPackWriter();
  sw.writeArrayHeader(4);
  sw.writeArrayHeader(upserts.length);
  for (const [tid, bytes] of upserts) {
    sw.writeArrayHeader(2);
    sw.writeUint(tid);
    sw.writeBytes(bytes);
  }
  sw.writeArrayHeader(0);
  sw.writeArrayHeader(0);
  sw.writeArrayHeader(0);

  const w = new MsgPackWriter();
  w.writeArrayHeader(2);
  w.writeUint(SERVER_FRAME_TICK);
  w.writeArrayHeader(4);
  w.writeUint64(tick);
  w.writeBool(reset);
  w.writeBytes(sw.toUint8Array());
  w.writeBytes(new Uint8Array(0));
  return w.toUint8Array();
}

const flush = () => new Promise<void>((resolve) => setTimeout(resolve, 10));

test("controlled entities replay against complete snapshots and rebase on link or actor changes", async () => {
  const transport = new FakeTransport();
  const session = new ShardSession({ url: "ws://test", transport }, SCHEMA);
  const state = session.map<bigint, PoseRow>(1, "game.State", codecU64, codecPose);
  const owner = session.map<bigint, PoseRow>(2, "game.Owner", codecU64, codecPose);
  session.start();
  transport.handlers?.onOpen();
  transport.handlers?.onMessage(encodeHello(20));
  await flush();

  let online = true;
  const link = {
    get baselineId() {
      return session.baselineId;
    },
    get worldId() {
      return session.worldId;
    },
    get tickRate() {
      return session.tickRate;
    },
    get online() {
      return online;
    },
    uploading: false,
  };
  const row = (typeId: number, seq: bigint): readonly [number, Uint8Array] => [
    typeId,
    encodeSection([[1n, { seq }]]),
  ];
  const sent: number[] = [];
  const corrections: bigint[] = [];
  const driver = control(link, {
    state,
    owner,
    through: (cursor) => Number(cursor.seq),
    simulate: (pose, input: bigint) => ({ ...pose, seq: pose.seq + input }),
    send: async (first, batch) => {
      sent.push(first + batch.length - 1);
    },
    corrected: (_before, after) => corrections.push(after.seq),
  });
  assert.equal(driver.advance(0, 1n), undefined);
  transport.handlers?.onMessage(encodeBaseline(0n, [row(1, 100n), row(2, 10n)]));
  await session.ready;
  assert.equal(driver.advance(0.1, 3n)?.seq, 106n);
  assert.equal(driver.pending, 2);
  transport.handlers?.onMessage(encodeTick(1n, [row(2, 11n), row(1, 101n)]));
  await flush();
  assert.equal(driver.advance(0.05, 0n)?.seq, 104n);
  assert.deepEqual(corrections, [104n]);
  online = false;
  assert.equal(driver.advance(1, 3n)?.seq, 104n);
  transport.handlers?.onMessage(encodeBaseline(0n, [row(1, 90n), row(2, 8n)]));
  await flush();
  online = true;
  assert.equal(driver.advance(0.05, 1n)?.seq, 91n);
  assert.equal(driver.pending, 1);
  // Reset world (worldId increments) -> fresh InputStream sequence starts at 1
  transport.handlers?.onMessage(encodeBaseline(0n, [row(1, 1n), row(2, 0n)], true));
  await flush();
  assert.equal(driver.advance(0.05, 2n)?.seq, 3n);
  assert.deepEqual(sent, [12, 13, 14, 1]);
  await Promise.resolve();
  driver.advance(0.2);
  assert.deepEqual(sent, [12, 13, 14, 1, 1]);
  transport.handlers?.onMessage(encodeTick(1n, [row(2, 1n), row(1, 3n)]));
  await flush();
  driver.advance(0.3);
  assert.equal(driver.pending, 0);
  assert.equal(sent.length, 5);
  assert.throws(() => driver.advance(Infinity, 1n), RangeError);
  session.close();
});

test("a slow upload coalesces controls until the next available send", async () => {
  const transport = new FakeTransport();
  const session = new ShardSession({ url: "ws://test", transport }, SCHEMA);
  const pose = session.map<bigint, PoseRow>(1, "game.Pose", codecU64, codecPose);
  const owner = session.map<bigint, PoseRow>(2, "game.Owner", codecU64, codecPose);
  session.start();
  transport.handlers?.onOpen();
  transport.handlers?.onMessage(encodeHello(20));

  const link = { baselineId: 1, worldId: 1, tickRate: 20, online: true, uploading: true };
  const row = (typeId: number, seq: bigint): readonly [number, Uint8Array] => [
    typeId,
    encodeSection([[1n, { seq }]]),
  ];
  const sends: bigint[][] = [];
  let release!: () => void;
  const waiting = new Promise<void>((resolve) => {
    release = resolve;
  });
  const driver = control(link, {
    state: pose,
    owner,
    through: (cursor) => Number(cursor.seq),
    simulate: (p, distance: bigint) => ({ ...p, seq: p.seq + distance }),
    send: (_first, steps) => {
      sends.push(steps);
      return waiting;
    },
  });
  transport.handlers?.onMessage(encodeBaseline(0n, [row(1, 10n), row(2, 0n)]));
  await session.ready;

  driver.advance(0.05, 1n);
  driver.advance(0.05, 2n);
  driver.advance(0.05, 3n);
  driver.advance(0.05, 0n);
  assert.deepEqual(sends, [[1n]]);
  assert.equal(driver.state?.seq, 16n);
  assert.equal(driver.pending, 4);
  release();
  await waiting;
  link.uploading = false;
  transport.handlers?.onMessage(encodeTick(1n, [row(1, 11n), row(2, 1n)]));
  await flush();
  driver.advance(0.05);
  assert.deepEqual(sends, [[1n], [2n, 3n, 0n]]);
  assert.equal(driver.confirmed, 1);
  session.close();
});
