/// <reference lib="es2024.promise" />
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { createServer, type IncomingMessage } from "node:http";
import type { Duplex } from "node:stream";
import test from "node:test";
import { deflateRawSync } from "node:zlib";
import {
  CLIENT_FRAME_COMMAND_BATCH,
  CLIENT_FRAME_HELLO,
  CLOSE_FLOODED,
  CLOSE_LAGGED,
  CLOSE_REJECTED,
  CLOSE_REPLACED,
  CLOSE_SERVER_OLDER,
  CLOSE_STOPPING,
  CLOSE_UNAUTHORIZED,
  CLOSE_UPDATE_REQUIRED,
  CommandError,
  GOODBYE_FLOODED,
  GOODBYE_LAGGED,
  GOODBYE_REPLACED,
  GOODBYE_STOPPING,
  HELLO_OK,
  HELLO_REJECTED,
  HELLO_SERVER_OLDER,
  HELLO_UNAUTHORIZED,
  HELLO_UPDATE_REQUIRED,
  MsgPackReader,
  MsgPackWriter,
  REPLY_BAD_REQUEST,
  REPLY_INTERNAL,
  REPLY_OK,
  REPLY_REJECTED,
  REPLY_UNHANDLED,
  SERVER_FRAME_BASELINE,
  SERVER_FRAME_COMPRESSED_BASELINE,
  SERVER_FRAME_GOODBYE,
  SERVER_FRAME_HELLO,
  SERVER_FRAME_TICK,
  SessionEndError,
  WebSocketTransport,
  openShard,
  streamEndOfCloseCode,
  type Codec,
  type ConnectOptions,
  type SchemaDescriptor,
  type SessionStatus,
  type StreamEnd,
  type StreamEndKind,
  type Transport,
  type TransportHandlers,
} from "@argus-labs/world";

// -----------------------------------------------------------------------------
// Generated-Style Test Schema & Codecs (matching world/gen/typescript.go)
// -----------------------------------------------------------------------------

interface UnitRow {
  name: string;
  x: number;
  y: number;
}

interface MoveCmd {
  dx: number;
}

interface PingEvent {
  tag: string;
}

interface HandVal {
  gold: number;
}

const codecU64: Codec<bigint> = {
  read: (r) => r.readUint64(),
  write: (w, v) => w.writeUint64(v),
};

const codecU32: Codec<number> = {
  read: (r) => r.readUint(),
  write: (w, v) => w.writeUint(v),
};

const codecUnit: Codec<UnitRow> = {
  read: (r) => {
    const len = r.readArrayHeader();
    const name = len > 0 ? r.readString() : "";
    const x = len > 1 ? r.readFloat64() : 0;
    const y = len > 2 ? r.readFloat64() : 0;
    for (let i = 3; i < len; i++) r.skip();
    return { name, x, y };
  },
  write: (w, v) => {
    w.writeArrayHeader(3);
    w.writeString(v.name);
    w.writeFloat64(v.x);
    w.writeFloat64(v.y);
  },
};

const codecMove: Codec<MoveCmd> = {
  read: (r) => {
    const len = r.readArrayHeader();
    const dx = len > 0 ? r.readInt() : 0;
    for (let i = 1; i < len; i++) r.skip();
    return { dx };
  },
  write: (w, v) => {
    w.writeArrayHeader(1);
    w.writeInt(v.dx);
  },
};

const codecPing: Codec<PingEvent> = {
  read: (r) => {
    const len = r.readArrayHeader();
    const tag = len > 0 ? r.readString() : "";
    for (let i = 1; i < len; i++) r.skip();
    return { tag };
  },
  write: (w, v) => {
    w.writeArrayHeader(1);
    w.writeString(v.tag);
  },
};

const codecHand: Codec<HandVal> = {
  read: (r) => {
    const len = r.readArrayHeader();
    const gold = len > 0 ? r.readInt() : 0;
    for (let i = 1; i < len; i++) r.skip();
    return { gold };
  },
  write: (w, v) => {
    w.writeArrayHeader(1);
    w.writeInt(v.gold);
  },
};

const TYPE_UNIT = 1001;
const TYPE_ROUND = 1002;
const TYPE_HAND = 1003;
const TYPE_MOVE = 1004;
const TYPE_PING = 1005;
const TYPE_UNKNOWN = 9999;

const SCHEMA: SchemaDescriptor = {
  protocolVersion: 4,
  schemaHash: "sha256-test-hash-v4",
  schemaRevision: 3n,
  acceptedHashes: ["sha256-test-hash-v3", "sha256-test-hash-v2"],
};

function connectGame(options: ConnectOptions) {
  return openShard(options, SCHEMA, (s) => ({
    maps: {
      units: s.map<bigint, UnitRow>(TYPE_UNIT, "game.Unit", codecU64, codecUnit),
    },
    vars: {
      round: s.var<number>(TYPE_ROUND, "game.Round", codecU32),
    },
    playerVars: {
      hand: s.playerVar<HandVal>(TYPE_HAND, "game.Hand", codecHand),
    },
    commands: {
      move: s.command<MoveCmd>(TYPE_MOVE, "game.Move", codecMove),
    },
    events: {
      ping: s.event<PingEvent>(TYPE_PING, "game.Ping", codecPing),
    },
  }));
}

// -----------------------------------------------------------------------------
// Wire Frame Encoders (matching world/sync/wire.go & builder.go)
// -----------------------------------------------------------------------------

function encodePayload<T>(codec: Codec<T>, val: T): Uint8Array {
  const w = new MsgPackWriter();
  codec.write(w, val);
  return w.toUint8Array();
}

function encodeMapRows<K, V>(
  keyCodec: Codec<K>,
  valCodec: Codec<V>,
  rows: ReadonlyArray<readonly [K, V]>,
): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(rows.length);
  for (const [k, v] of rows) {
    w.writeArrayHeader(2);
    keyCodec.write(w, k);
    valCodec.write(w, v);
  }
  return w.toUint8Array();
}

function encodeMapKeys<K>(keyCodec: Codec<K>, keys: readonly K[]): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(keys.length);
  for (const k of keys) keyCodec.write(w, k);
  return w.toUint8Array();
}

function encodeServerHello(
  status: number,
  opts?: {
    schemaHash?: string;
    schemaRevision?: bigint;
    tickRateHz?: number;
    sessionId?: string;
    message?: string;
  },
): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(2);
  w.writeUint(SERVER_FRAME_HELLO);
  w.writeArrayHeader(6);
  w.writeUint(status);
  w.writeString(opts?.schemaHash ?? SCHEMA.schemaHash);
  w.writeUint64(opts?.schemaRevision ?? SCHEMA.schemaRevision);
  w.writeUint(opts?.tickRateHz ?? 20);
  w.writeString(opts?.sessionId ?? "sess-1");
  w.writeString(opts?.message ?? "");
  return w.toUint8Array();
}

function encodeBaselineBody(opts: {
  tick: bigint;
  reset?: boolean;
  maps?: ReadonlyArray<readonly [number, Uint8Array]>;
  vars?: ReadonlyArray<readonly [number, Uint8Array]>;
  players?: ReadonlyArray<readonly [number, Uint8Array]>;
}): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(5);
  w.writeUint64(opts.tick);
  w.writeBool(opts.reset ?? false);
  const maps = opts.maps ?? [];
  w.writeArrayHeader(maps.length);
  for (const [tid, bytes] of maps) {
    w.writeArrayHeader(2);
    w.writeUint(tid);
    w.writeBytes(bytes);
  }
  const vars = opts.vars ?? [];
  w.writeArrayHeader(vars.length);
  for (const [tid, bytes] of vars) {
    w.writeArrayHeader(2);
    w.writeUint(tid);
    w.writeBytes(bytes);
  }
  const players = opts.players ?? [];
  w.writeArrayHeader(players.length);
  for (const [tid, bytes] of players) {
    w.writeArrayHeader(2);
    w.writeUint(tid);
    w.writeBytes(bytes);
  }
  return w.toUint8Array();
}

function encodeBaseline(opts: Parameters<typeof encodeBaselineBody>[0]): Uint8Array {
  const body = encodeBaselineBody(opts);
  const header = new MsgPackWriter();
  header.writeArrayHeader(2);
  header.writeUint(SERVER_FRAME_BASELINE);
  const h = header.toUint8Array();
  const out = new Uint8Array(h.byteLength + body.byteLength);
  out.set(h, 0);
  out.set(body, h.byteLength);
  return out;
}

function encodeCompressedBaseline(opts: Parameters<typeof encodeBaselineBody>[0]): Uint8Array {
  const body = encodeBaselineBody(opts);
  const compressed = new Uint8Array(deflateRawSync(body));
  const w = new MsgPackWriter();
  w.writeArrayHeader(2);
  w.writeUint(SERVER_FRAME_COMPRESSED_BASELINE);
  w.writeArrayHeader(1);
  w.writeBytes(compressed);
  return w.toUint8Array();
}

function encodeTick(opts: {
  tick: bigint;
  reset?: boolean;
  mapUpserts?: ReadonlyArray<readonly [number, Uint8Array]>;
  mapDeletes?: ReadonlyArray<readonly [number, Uint8Array]>;
  vars?: ReadonlyArray<readonly [number, Uint8Array]>;
  broadcastEvents?: ReadonlyArray<readonly [number, number, Uint8Array]>;
  playerUpserts?: ReadonlyArray<readonly [number, Uint8Array]>;
  playerDeletes?: readonly number[];
  toEvents?: ReadonlyArray<readonly [number, number, Uint8Array]>;
  replies?: ReadonlyArray<readonly [bigint, number, string]>;
}): Uint8Array {
  const sw = new MsgPackWriter();
  sw.writeArrayHeader(4);

  const upserts = opts.mapUpserts ?? [];
  sw.writeArrayHeader(upserts.length);
  for (const [tid, bytes] of upserts) {
    sw.writeArrayHeader(2);
    sw.writeUint(tid);
    sw.writeBytes(bytes);
  }

  const deletes = opts.mapDeletes ?? [];
  sw.writeArrayHeader(deletes.length);
  for (const [tid, bytes] of deletes) {
    sw.writeArrayHeader(2);
    sw.writeUint(tid);
    sw.writeBytes(bytes);
  }

  const vars = opts.vars ?? [];
  sw.writeArrayHeader(vars.length);
  for (const [tid, bytes] of vars) {
    sw.writeArrayHeader(2);
    sw.writeUint(tid);
    sw.writeBytes(bytes);
  }

  const bcast = opts.broadcastEvents ?? [];
  sw.writeArrayHeader(bcast.length);
  for (const [ord, tid, payload] of bcast) {
    sw.writeArrayHeader(3);
    sw.writeUint(ord);
    sw.writeUint(tid);
    sw.writeBytes(payload);
  }
  const sharedBytes = sw.toUint8Array();

  const pUpserts = opts.playerUpserts ?? [];
  const pDeletes = opts.playerDeletes ?? [];
  const toEvs = opts.toEvents ?? [];
  const replies = opts.replies ?? [];
  let ownBytes: Uint8Array = new Uint8Array(0);
  if (pUpserts.length || pDeletes.length || toEvs.length || replies.length) {
    const ow = new MsgPackWriter();
    ow.writeArrayHeader(4);

    ow.writeArrayHeader(pUpserts.length);
    for (const [tid, bytes] of pUpserts) {
      ow.writeArrayHeader(2);
      ow.writeUint(tid);
      ow.writeBytes(bytes);
    }

    ow.writeArrayHeader(pDeletes.length);
    for (const tid of pDeletes) ow.writeUint(tid);

    ow.writeArrayHeader(toEvs.length);
    for (const [ord, tid, payload] of toEvs) {
      ow.writeArrayHeader(3);
      ow.writeUint(ord);
      ow.writeUint(tid);
      ow.writeBytes(payload);
    }

    ow.writeArrayHeader(replies.length);
    for (const [seq, code, msg] of replies) {
      ow.writeArrayHeader(3);
      ow.writeUint64(seq);
      ow.writeUint(code);
      ow.writeString(msg);
    }
    ownBytes = ow.toUint8Array();
  }

  const w = new MsgPackWriter();
  w.writeArrayHeader(2);
  w.writeUint(SERVER_FRAME_TICK);
  w.writeArrayHeader(4);
  w.writeUint64(opts.tick);
  w.writeBool(opts.reset ?? false);
  w.writeBytes(sharedBytes);
  w.writeBytes(ownBytes);
  return w.toUint8Array();
}

function encodeGoodbye(reason: number, message: string): Uint8Array {
  const w = new MsgPackWriter();
  w.writeArrayHeader(2);
  w.writeUint(SERVER_FRAME_GOODBYE);
  w.writeArrayHeader(2);
  w.writeUint(reason);
  w.writeString(message);
  return w.toUint8Array();
}

function decodeClientHello(raw: Uint8Array) {
  const r = new MsgPackReader(raw);
  assert.equal(r.readArrayHeader(), 2);
  assert.equal(r.readUint(), CLIENT_FRAME_HELLO);
  assert.equal(r.readArrayHeader(), 6);
  const protocolVersion = r.readUint();
  const schemaHash = r.readString();
  const schemaRevision = r.readUint64();
  const accLen = r.readArrayHeader();
  const acceptedHashes: string[] = [];
  for (let i = 0; i < accLen; i++) acceptedHashes.push(r.readString());
  const authToken = r.readString();
  const devPlayer = r.readString();
  assert.equal(r.remaining, 0);
  return { protocolVersion, schemaHash, schemaRevision, acceptedHashes, authToken, devPlayer };
}

function decodeCommandBatch(raw: Uint8Array) {
  const r = new MsgPackReader(raw);
  assert.equal(r.readArrayHeader(), 2);
  assert.equal(r.readUint(), CLIENT_FRAME_COMMAND_BATCH);
  const count = r.readArrayHeader();
  const cmds: Array<{ seq: bigint; typeId: number; payload: Uint8Array }> = [];
  for (let i = 0; i < count; i++) {
    assert.equal(r.readArrayHeader(), 3);
    cmds.push({ seq: r.readUint64(), typeId: r.readUint(), payload: r.readBytes() });
  }
  assert.equal(r.remaining, 0);
  return cmds;
}

// -----------------------------------------------------------------------------
// FakeTransport
// -----------------------------------------------------------------------------

class FakeTransport implements Transport {
  connectCount = 0;
  lastUrl = "";
  handlers?: TransportHandlers;
  readonly sent: Uint8Array[] = [];
  closedCount = 0;
  onConnectHook?: (attempt: number, handlers: TransportHandlers) => void;

  connect(url: string, handlers: TransportHandlers): void {
    this.connectCount++;
    this.lastUrl = url;
    this.handlers = handlers;
    this.onConnectHook?.(this.connectCount, handlers);
  }

  send(data: Uint8Array): void {
    this.sent.push(data.slice());
  }

  close(): void {
    this.closedCount++;
  }

  emitOpen(): void {
    this.handlers?.onOpen();
  }

  emitMessage(data: Uint8Array): void {
    this.handlers?.onMessage(data);
  }

  emitClose(code: number, reason = ""): void {
    this.handlers?.onClose(code, reason);
  }
}

const flush = () => new Promise<void>((resolve) => setTimeout(resolve, 15));

// -----------------------------------------------------------------------------
// Tests
// -----------------------------------------------------------------------------

test("ClientHello framing, ServerHello OK, Baseline state, insertion order, and listeners", async () => {
  const transport = new FakeTransport();
  const game = connectGame({
    url: "ws://127.0.0.1:8080/ws",
    devPlayer: "alice",
    authToken: "tok-123",
    transport,
  });

  const statuses: SessionStatus[] = [];
  const baselines: Array<[bigint, boolean]> = [];
  const mapChanges: Array<[bigint, string, string | undefined]> = [];
  const varChanges: number[] = [];
  const handChanges: Array<number | undefined> = [];

  game.onStatus((s) => statuses.push(s));
  game.onBaseline((tick, reset) => baselines.push([tick, reset]));
  game.maps.units.onChange((k, ch, v) => mapChanges.push([k, ch, v?.name]));
  game.vars.round.onChange((v) => varChanges.push(v));
  game.playerVars.hand.onChange((v) => handChanges.push(v?.gold));

  assert.equal(game.status, "connecting");
  transport.emitOpen();

  assert.equal(transport.sent.length, 1);
  const hello = decodeClientHello(transport.sent[0]);
  assert.deepEqual(hello, {
    protocolVersion: 4,
    schemaHash: SCHEMA.schemaHash,
    schemaRevision: 3n,
    acceptedHashes: ["sha256-test-hash-v3", "sha256-test-hash-v2"],
    authToken: "tok-123",
    devPlayer: "alice",
  });

  transport.emitMessage(encodeServerHello(HELLO_OK, { tickRateHz: 30, sessionId: "s-42" }));
  transport.emitMessage(
    encodeBaseline({
      tick: 10n,
      maps: [
        [
          TYPE_UNIT,
          encodeMapRows(codecU64, codecUnit, [
            [50n, { name: "beta", x: 2, y: 3 }],
            [10n, { name: "alpha", x: 1, y: 0 }],
          ]),
        ],
        // Unknown map in baseline must be skipped cleanly
        [TYPE_UNKNOWN, encodeMapRows(codecU64, codecUnit, [[99n, { name: "future", x: 0, y: 0 }]])],
      ],
      vars: [
        [TYPE_ROUND, encodePayload(codecU32, 7)],
        [TYPE_UNKNOWN, encodePayload(codecU32, 123)],
      ],
      players: [
        [TYPE_HAND, encodePayload(codecHand, { gold: 500 })],
        [TYPE_UNKNOWN, encodePayload(codecHand, { gold: 999 })],
      ],
    }),
  );

  await game.ready;
  assert.equal(game.status, "connected");
  assert.equal(game.tick, 10n);
  assert.equal(game.tickRate, 30);
  assert.equal(game.session.sessionId, "s-42");

  // Insertion order preserved (50n before 10n!)
  assert.deepEqual(Array.from(game.maps.units.keys()), [50n, 10n]);
  assert.equal(game.maps.units.get(50n)?.name, "beta");
  assert.equal(game.maps.units.get(10n)?.name, "alpha");
  assert.equal(game.maps.units.size, 2);
  assert.equal(game.vars.round.has(), true);
  assert.equal(game.vars.round.get(), 7);
  assert.equal(game.playerVars.hand.has(), true);
  assert.equal(game.playerVars.hand.get()?.gold, 500);

  assert.deepEqual(statuses, ["connected"]);
  assert.deepEqual(baselines, [[10n, false]]);
  assert.deepEqual(mapChanges, [
    [50n, "insert", "beta"],
    [10n, "insert", "alpha"],
  ]);
  assert.deepEqual(varChanges, [7]);
  assert.deepEqual(handChanges, [500]);

  game.close();
  assert.equal(game.status, "closed");
});

test("ServerHello statuses: UPDATE_REQUIRED terminal, REJECTED terminal, SERVER_OLDER retries, UNAUTHORIZED refreshes token", async () => {
  // 1. UPDATE_REQUIRED is terminal and NEVER reconnects even when reconnect=true
  {
    const transport = new FakeTransport();
    const ends: StreamEnd[] = [];
    const game = connectGame({
      url: "ws://test",
      devPlayer: "alice",
      transport,
      reconnect: true,
      reconnectDelayMs: 5,
    });
    game.onEnd((e) => ends.push(e));
    transport.emitOpen();
    transport.emitMessage(encodeServerHello(HELLO_UPDATE_REQUIRED, { message: "client too old" }));
    // Server also closes socket with 4004 right after hello — must NOT double-fire onEnd!
    transport.emitClose(CLOSE_UPDATE_REQUIRED, "client too old");

    await assert.rejects(game.ready, (err: unknown) => {
      assert.ok(err instanceof SessionEndError);
      assert.equal(err.end.kind, "update_required");
      assert.equal(err.end.code, CLOSE_UPDATE_REQUIRED);
      assert.equal(err.end.terminal, true);
      return true;
    });
    await flush();
    assert.equal(transport.connectCount, 1);
    assert.equal(ends.length, 1);
    assert.equal(ends[0].kind, "update_required");
    assert.equal(game.status, "closed");
  }

  // 2. REJECTED is terminal and NEVER reconnects
  {
    const transport = new FakeTransport();
    const ends: StreamEnd[] = [];
    const game = connectGame({
      url: "ws://test",
      devPlayer: "alice",
      transport,
      reconnect: true,
      reconnectDelayMs: 5,
    });
    game.onEnd((e) => ends.push(e));
    transport.emitOpen();
    transport.emitMessage(encodeServerHello(HELLO_REJECTED, { message: "banned" }));
    transport.emitClose(CLOSE_REJECTED, "banned");

    await assert.rejects(game.ready, /banned/);
    await flush();
    assert.equal(transport.connectCount, 1);
    assert.equal(ends.length, 1);
    assert.equal(ends[0].kind, "failed");
    assert.equal(ends[0].code, CLOSE_REJECTED);
  }

  // 3. SERVER_OLDER retries when reconnect=true and succeeds on attempt 2
  {
    const transport = new FakeTransport();
    const ends: StreamEnd[] = [];
    const statuses: SessionStatus[] = [];
    transport.onConnectHook = (attempt, h) => {
      queueMicrotask(() => {
        h.onOpen();
        if (attempt === 1) {
          h.onMessage(encodeServerHello(HELLO_SERVER_OLDER, { message: "rolling upgrade" }));
          h.onClose(CLOSE_SERVER_OLDER, "rolling upgrade");
        } else {
          h.onMessage(encodeServerHello(HELLO_OK));
          h.onMessage(encodeBaseline({ tick: 1n }));
        }
      });
    };
    const game = connectGame({
      url: "ws://test",
      devPlayer: "alice",
      transport,
      reconnect: true,
      reconnectDelayMs: 5,
    });
    game.onEnd((e) => ends.push(e));
    game.onStatus((s) => statuses.push(s));

    await game.ready;
    assert.equal(transport.connectCount, 2);
    assert.equal(ends.length, 1);
    assert.equal(ends[0].kind, "unavailable");
    assert.equal(ends[0].code, CLOSE_SERVER_OLDER);
    assert.deepEqual(statuses, ["reconnecting", "connected"]);
    game.close();
  }

  // 4. UNAUTHORIZED calls authToken factory again on reconnect and succeeds
  {
    const transport = new FakeTransport();
    let tokenCalls = 0;
    const seenTokens: string[] = [];
    transport.onConnectHook = (attempt, h) => {
      queueMicrotask(() => {
        h.onOpen();
      });
      void attempt;
      void h;
    };
    const origSend = transport.send.bind(transport);
    transport.send = (data) => {
      origSend(data);
      const hello = decodeClientHello(data);
      seenTokens.push(hello.authToken);
      if (hello.authToken === "expired") {
        transport.emitMessage(encodeServerHello(HELLO_UNAUTHORIZED, { message: "expired" }));
        transport.emitClose(CLOSE_UNAUTHORIZED, "expired");
      } else {
        transport.emitMessage(encodeServerHello(HELLO_OK));
        transport.emitMessage(encodeBaseline({ tick: 2n }));
      }
    };

    const game = connectGame({
      url: "ws://test",
      transport,
      reconnect: true,
      reconnectDelayMs: 5,
      authToken: async () => (++tokenCalls === 1 ? "expired" : "fresh-token"),
    });

    await game.ready;
    assert.equal(tokenCalls, 2);
    assert.deepEqual(seenTokens, ["expired", "fresh-token"]);
    assert.equal(game.tick, 2n);
    game.close();
  }

  // 5. UNAUTHORIZED with static string authToken does NOT loop forever
  {
    const transport = new FakeTransport();
    const game = connectGame({
      url: "ws://test",
      authToken: "static-bad",
      transport,
      reconnect: true,
      reconnectDelayMs: 5,
    });
    transport.emitOpen();
    transport.emitMessage(encodeServerHello(HELLO_UNAUTHORIZED, { message: "bad static token" }));
    await assert.rejects(game.ready, (err: unknown) => {
      assert.ok(err instanceof SessionEndError);
      assert.equal(err.end.kind, "unauthorized");
      assert.equal(err.end.code, CLOSE_UNAUTHORIZED);
      return true;
    });
    await flush();
    assert.equal(transport.connectCount, 1);
  }
});

test("CompressedBaseline (deflate-raw) preserves strict frame ordering when a Tick arrives immediately behind it", async () => {
  const transport = new FakeTransport();
  const game = connectGame({ url: "ws://test", devPlayer: "alice", transport });

  const order: string[] = [];
  game.onBaseline((tick) => order.push(`baseline:${tick}`));
  game.onTick((tick) => order.push(`tick:${tick}`));

  // Build > 4 KiB baseline payload so it compresses heavily
  const bigRows: Array<readonly [bigint, UnitRow]> = [];
  for (let i = 1; i <= 150; i++) {
    bigRows.push([BigInt(i), { name: `unit-with-long-name-${String(i).padStart(3, "0")}`, x: i, y: -i }]);
  }

  transport.emitOpen();
  // Fire Hello, CompressedBaseline (async inflateRaw!), and Tick synchronously back-to-back!
  transport.emitMessage(encodeServerHello(HELLO_OK));
  transport.emitMessage(
    encodeCompressedBaseline({
      tick: 100n,
      maps: [[TYPE_UNIT, encodeMapRows(codecU64, codecUnit, bigRows)]],
      vars: [[TYPE_ROUND, encodePayload(codecU32, 1)]],
    }),
  );
  transport.emitMessage(
    encodeTick({
      tick: 101n,
      mapUpserts: [[TYPE_UNIT, encodeMapRows(codecU64, codecUnit, [[1n, { name: "updated-1", x: 99, y: 99 }]])]],
      vars: [[TYPE_ROUND, encodePayload(codecU32, 2)]],
    }),
  );

  await game.ready;
  await flush();

  assert.deepEqual(order, ["baseline:100", "tick:101"]);
  assert.equal(game.tick, 101n);
  assert.equal(game.maps.units.size, 150);
  assert.equal(game.maps.units.get(1n)?.name, "updated-1");
  assert.equal(game.maps.units.get(150n)?.name, "unit-with-long-name-150");
  assert.equal(game.vars.round.get(), 2);
  game.close();
});

test("Tick skips unknown typeIds, merges Broadcast/To events by orderIdx, handles deletes and reset", async () => {
  const transport = new FakeTransport();
  const game = connectGame({ url: "ws://test", devPlayer: "alice", transport });

  const events: Array<[string, bigint]> = [];
  const mapLog: Array<[bigint, string, string | undefined]> = [];
  const handLog: Array<number | undefined> = [];
  const resets: bigint[] = [];

  game.events.ping.on((ev, tick) => events.push([ev.tag, tick]));
  game.maps.units.onChange((k, ch, v) => mapLog.push([k, ch, v?.name]));
  game.playerVars.hand.onChange((v) => handLog.push(v?.gold));
  game.onReset((tick) => resets.push(tick));

  transport.emitOpen();
  transport.emitMessage(encodeServerHello(HELLO_OK));
  transport.emitMessage(
    encodeBaseline({
      tick: 1n,
      maps: [[TYPE_UNIT, encodeMapRows(codecU64, codecUnit, [[1n, { name: "a", x: 0, y: 0 }]])]],
      players: [[TYPE_HAND, encodePayload(codecHand, { gold: 10 })]],
    }),
  );
  await game.ready;
  mapLog.length = 0;
  handLog.length = 0;

  // Tick 2: unknown sections skipped, Broadcast + To interleaved by orderIdx, unit update/insert/delete, hand delete
  transport.emitMessage(
    encodeTick({
      tick: 2n,
      mapUpserts: [
        [TYPE_UNKNOWN, encodeMapRows(codecU64, codecUnit, [[777n, { name: "ignored", x: 0, y: 0 }]])],
        [
          TYPE_UNIT,
          encodeMapRows(codecU64, codecUnit, [
            [1n, { name: "a-updated", x: 1, y: 1 }],
            [2n, { name: "b", x: 2, y: 2 }],
          ]),
        ],
      ],
      mapDeletes: [
        [TYPE_UNKNOWN, encodeMapKeys(codecU64, [777n])],
        [TYPE_UNIT, encodeMapKeys(codecU64, [1n])],
      ],
      vars: [
        [TYPE_UNKNOWN, encodePayload(codecU32, 999)],
        [TYPE_ROUND, encodePayload(codecU32, 4)],
      ],
      broadcastEvents: [
        [0, TYPE_PING, encodePayload(codecPing, { tag: "bcast-0" })],
        [2, TYPE_UNKNOWN, encodePayload(codecPing, { tag: "unknown-ev" })],
        [3, TYPE_PING, encodePayload(codecPing, { tag: "bcast-3" })],
      ],
      playerUpserts: [[TYPE_UNKNOWN, encodePayload(codecHand, { gold: 999 })]],
      playerDeletes: [TYPE_UNKNOWN, TYPE_HAND],
      toEvents: [
        [1, TYPE_PING, encodePayload(codecPing, { tag: "to-1" })],
        [4, TYPE_PING, encodePayload(codecPing, { tag: "to-4" })],
      ],
    }),
  );
  await flush();

  assert.equal(game.tick, 2n);
  assert.equal(game.maps.units.has(1n), false);
  assert.equal(game.maps.units.get(2n)?.name, "b");
  assert.equal(game.vars.round.get(), 4);
  assert.equal(game.playerVars.hand.has(), false);
  assert.equal(game.playerVars.hand.get(), undefined);
  assert.deepEqual(events, [
    ["bcast-0", 2n],
    ["to-1", 2n],
    ["bcast-3", 2n],
    ["to-4", 2n],
  ]);
  assert.deepEqual(mapLog, [
    [1n, "update", "a-updated"],
    [2n, "insert", "b"],
    [1n, "delete", undefined],
  ]);
  assert.deepEqual(handLog, [undefined]);

  // Tick 3: reset = true clears old state and fires onReset
  mapLog.length = 0;
  transport.emitMessage(
    encodeTick({
      tick: 3n,
      reset: true,
      mapUpserts: [[TYPE_UNIT, encodeMapRows(codecU64, codecUnit, [[9n, { name: "fresh", x: 0, y: 0 }]])]],
    }),
  );
  await flush();

  assert.deepEqual(resets, [3n]);
  assert.equal(game.maps.units.has(2n), false);
  assert.equal(game.maps.units.get(9n)?.name, "fresh");
  assert.equal(game.vars.round.has(), false);
  assert.deepEqual(mapLog, [
    [2n, "delete", undefined],
    [9n, "insert", "fresh"],
  ]);
  game.close();
});

test("commands batch cleanly and settle OK and all CommandError codes", async () => {
  let clockMs = 100;
  const transport = new FakeTransport();
  const game = connectGame({
    url: "ws://test",
    devPlayer: "alice",
    transport,
    now: () => clockMs,
  });

  // Calling command before connected rejects
  await assert.rejects(game.commands.move({ dx: 1 }), /not connected/);

  transport.emitOpen();
  transport.emitMessage(encodeServerHello(HELLO_OK));
  transport.emitMessage(encodeBaseline({ tick: 1n }));
  await game.ready;

  // Send 5 commands in one turn -> batched into ONE CommandBatch frame!
  const p1 = game.commands.move({ dx: 1 });
  const p2 = game.commands.move({ dx: 2 });
  const p3 = game.commands.move({ dx: 3 });
  const p4 = game.commands.move({ dx: 4 });
  const p5 = game.commands.move({ dx: 5 });
  assert.equal(game.pendingCommands, 5);

  await Promise.resolve();
  // sent[0] = ClientHello, sent[1] = CommandBatch
  assert.equal(transport.sent.length, 2);
  const batch = decodeCommandBatch(transport.sent[1]);
  assert.equal(batch.length, 5);
  assert.deepEqual(
    batch.map((c) => [c.seq, c.typeId]),
    [
      [1n, TYPE_MOVE],
      [2n, TYPE_MOVE],
      [3n, TYPE_MOVE],
      [4n, TYPE_MOVE],
      [5n, TYPE_MOVE],
    ],
  );
  // Decode payload of first command
  assert.deepEqual(codecMove.read(new MsgPackReader(batch[0].payload)), { dx: 1 });

  clockMs += 25;
  transport.emitMessage(
    encodeTick({
      tick: 2n,
      replies: [
        [1n, REPLY_OK, ""],
        [2n, REPLY_REJECTED, "out of stamina"],
        [3n, REPLY_BAD_REQUEST, "bad payload"],
        [4n, REPLY_UNHANDLED, "not handled"],
        [5n, REPLY_INTERNAL, "boom"],
      ],
    }),
  );

  await p1;
  await assert.rejects(p2, (err: unknown) => {
    assert.ok(err instanceof CommandError);
    assert.equal(err.code, "rejected");
    assert.equal(err.message, "out of stamina");
    return true;
  });
  await assert.rejects(p3, (err: unknown) => {
    assert.ok(err instanceof CommandError);
    assert.equal(err.code, "bad_request");
    return true;
  });
  await assert.rejects(p4, (err: unknown) => {
    assert.ok(err instanceof CommandError);
    assert.equal(err.code, "unhandled");
    return true;
  });
  await assert.rejects(p5, (err: unknown) => {
    assert.ok(err instanceof CommandError);
    assert.equal(err.code, "internal");
    return true;
  });

  assert.equal(game.pendingCommands, 0);
  assert.equal(game.clock.commandLatencyMs, 25);

  // Invalid encode rejects without consuming sequence number
  await assert.rejects(game.commands.move({ dx: 1.5 }), RangeError);
  const p6 = game.commands.move({ dx: 6 });
  await Promise.resolve();
  const batch2 = decodeCommandBatch(transport.sent[2]);
  assert.equal(batch2[0].seq, 6n);

  // Disconnect rejects in-flight command
  transport.emitMessage(encodeGoodbye(GOODBYE_REPLACED, "newer session"));
  await assert.rejects(p6, (err: unknown) => {
    assert.ok(err instanceof SessionEndError);
    assert.equal(err.end.kind, "superseded");
    return true;
  });
});

test("WS close codes 4001-4008 and Goodbye reasons map 1-to-1 to StreamEndKind", async () => {
  const codeCases: Array<[number, StreamEndKind, boolean]> = [
    [CLOSE_REPLACED, "superseded", true],
    [CLOSE_FLOODED, "failed", true],
    [CLOSE_UNAUTHORIZED, "unauthorized", false],
    [CLOSE_UPDATE_REQUIRED, "update_required", true],
    [CLOSE_LAGGED, "unavailable", false],
    [CLOSE_STOPPING, "unavailable", false],
    [CLOSE_SERVER_OLDER, "unavailable", false],
    [CLOSE_REJECTED, "failed", true],
    [1001, "unavailable", false],
    [1006, "closed", false],
  ];

  for (const [code, expectedKind, expectedTerminal] of codeCases) {
    assert.equal(streamEndOfCloseCode(code), expectedKind, `code ${code}`);

    const transport = new FakeTransport();
    const ends: StreamEnd[] = [];
    const game = connectGame({
      url: "ws://test",
      devPlayer: "alice",
      transport,
      reconnect: false,
    });
    game.onEnd((e) => ends.push(e));
    transport.emitOpen();
    transport.emitMessage(encodeServerHello(HELLO_OK));
    transport.emitMessage(encodeBaseline({ tick: 1n }));
    await game.ready;

    transport.emitClose(code, `reason-${code}`);
    await flush();
    assert.equal(ends.length, 1);
    assert.equal(ends[0].kind, expectedKind);
    assert.equal(ends[0].code, code);
    assert.equal(ends[0].terminal, expectedTerminal);
    assert.equal(ends[0].message, `reason-${code}`);
  }

  // Goodbye reasons
  const goodbyeCases: Array<[number, StreamEndKind, number, boolean]> = [
    [GOODBYE_REPLACED, "superseded", CLOSE_REPLACED, true],
    [GOODBYE_FLOODED, "failed", CLOSE_FLOODED, true],
    [GOODBYE_LAGGED, "unavailable", CLOSE_LAGGED, false],
    [GOODBYE_STOPPING, "unavailable", CLOSE_STOPPING, false],
  ];

  for (const [reason, expectedKind, expectedCode, expectedTerminal] of goodbyeCases) {
    const transport = new FakeTransport();
    const ends: StreamEnd[] = [];
    const game = connectGame({
      url: "ws://test",
      devPlayer: "alice",
      transport,
      reconnect: false,
    });
    game.onEnd((e) => ends.push(e));
    transport.emitOpen();
    transport.emitMessage(encodeServerHello(HELLO_OK));
    transport.emitMessage(encodeBaseline({ tick: 1n }));
    await game.ready;

    transport.emitMessage(encodeGoodbye(reason, `bye-${reason}`));
    // Follow-up close frame from server must be ignored (no duplicate onEnd)
    transport.emitClose(expectedCode, `bye-${reason}`);
    await flush();

    assert.equal(ends.length, 1);
    assert.equal(ends[0].kind, expectedKind);
    assert.equal(ends[0].code, expectedCode);
    assert.equal(ends[0].terminal, expectedTerminal);
  }
});

// -----------------------------------------------------------------------------
// Minimal RFC 6455 Binary WebSocket Test Server (zero npm deps!)
// -----------------------------------------------------------------------------

function writeWsFrame(socket: Duplex, opcode: number, payload: Uint8Array): void {
  const len = payload.byteLength;
  let header: Buffer;
  if (len < 126) {
    header = Buffer.from([0x80 | opcode, len]);
  } else if (len < 65536) {
    header = Buffer.alloc(4);
    header[0] = 0x80 | opcode;
    header[1] = 126;
    header.writeUInt16BE(len, 2);
  } else {
    header = Buffer.alloc(10);
    header[0] = 0x80 | opcode;
    header[1] = 127;
    header.writeBigUInt64BE(BigInt(len), 2);
  }
  socket.write(Buffer.concat([header, payload]));
}

function writeWsClose(socket: Duplex, code: number, reason: string): void {
  const reasonBytes = Buffer.from(reason, "utf8");
  const payload = Buffer.alloc(2 + reasonBytes.byteLength);
  payload.writeUInt16BE(code, 0);
  reasonBytes.copy(payload, 2);
  writeWsFrame(socket, 0x8, payload);
  socket.end();
}

function parseWsFrames(buf: Buffer): { frames: Array<{ opcode: number; payload: Uint8Array }>; rest: Buffer } {
  const frames: Array<{ opcode: number; payload: Uint8Array }> = [];
  let offset = 0;
  while (offset + 2 <= buf.length) {
    const opcode = buf[offset] & 0x0f;
    const masked = (buf[offset + 1] & 0x80) !== 0;
    let len = buf[offset + 1] & 0x7f;
    let pos = offset + 2;
    if (len === 126) {
      if (pos + 2 > buf.length) break;
      len = buf.readUInt16BE(pos);
      pos += 2;
    } else if (len === 127) {
      if (pos + 8 > buf.length) break;
      len = Number(buf.readBigUInt64BE(pos));
      pos += 8;
    }
    const maskLen = masked ? 4 : 0;
    if (pos + maskLen + len > buf.length) break;
    const payload = Buffer.alloc(len);
    if (masked) {
      const mask = buf.subarray(pos, pos + 4);
      pos += 4;
      for (let i = 0; i < len; i++) payload[i] = buf[pos + i] ^ mask[i & 3];
    } else {
      buf.copy(payload, 0, pos, pos + len);
    }
    frames.push({ opcode, payload: new Uint8Array(payload) });
    offset = pos + len;
  }
  return { frames, rest: buf.subarray(offset) };
}

test("WebSocketTransport live round-trip over real WebSocket (CompressedBaseline, CommandBatch, Tick, Close 4004)", async (t) => {
  const server = createServer();
  const sockets = new Set<Duplex>();

  server.on("upgrade", (req: IncomingMessage, socket: Duplex) => {
    sockets.add(socket);
    socket.on("close", () => sockets.delete(socket));
    const key = req.headers["sec-websocket-key"];
    assert.ok(typeof key === "string");
    const accept = createHash("sha1")
      .update(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
      .digest("base64");
    socket.write(
      `HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`,
    );

    let pending: Buffer = Buffer.alloc(0);
    socket.on("data", (chunk: Buffer) => {
      pending = Buffer.concat([pending, chunk]);
      const parsed = parseWsFrames(pending);
      pending = parsed.rest;
      for (const frame of parsed.frames) {
        if (frame.opcode === 0x8) {
          socket.end();
          return;
        }
        if (frame.opcode !== 0x2) continue;

        const r = new MsgPackReader(frame.payload);
        assert.equal(r.readArrayHeader(), 2);
        const kind = r.readUint();
        if (kind === CLIENT_FRAME_HELLO) {
          const hello = decodeClientHello(frame.payload);
          if (hello.devPlayer === "outdated") {
            writeWsClose(socket, CLOSE_UPDATE_REQUIRED, "upgrade app");
            return;
          }
          writeWsFrame(socket, 0x2, encodeServerHello(HELLO_OK, { tickRateHz: 20, sessionId: "live-1" }));
          writeWsFrame(
            socket,
            0x2,
            encodeCompressedBaseline({
              tick: 5n,
              maps: [[TYPE_UNIT, encodeMapRows(codecU64, codecUnit, [[1n, { name: "live-hero", x: 1, y: 2 }]])]],
            }),
          );
        } else if (kind === CLIENT_FRAME_COMMAND_BATCH) {
          const cmds = decodeCommandBatch(frame.payload);
          const replies = cmds.map((c) => [c.seq, REPLY_OK, ""] as const);
          writeWsFrame(
            socket,
            0x2,
            encodeTick({
              tick: 6n,
              mapUpserts: [
                [TYPE_UNIT, encodeMapRows(codecU64, codecUnit, [[1n, { name: "moved-hero", x: 5, y: 2 }]])],
              ],
              toEvents: [[0, TYPE_PING, encodePayload(codecPing, { tag: "ack-move" })]],
              replies,
            }),
          );
        }
      }
    });
  });

  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const addr = server.address();
  assert.ok(addr && typeof addr === "object");
  const wsUrl = `ws://127.0.0.1:${addr.port}/ws`;

  t.after(async () => {
    for (const s of sockets) s.destroy();
    await new Promise<void>((resolve) => server.close(() => resolve()));
  });

  // 1. Live happy path over real WebSocketTransport
  const game = connectGame({
    url: wsUrl,
    devPlayer: "alice",
    transport: new WebSocketTransport(),
  });
  const gotEvents: string[] = [];
  game.events.ping.on((ev) => gotEvents.push(ev.tag));

  await game.ready;
  assert.equal(game.tick, 5n);
  assert.equal(game.maps.units.get(1n)?.name, "live-hero");

  await game.commands.move({ dx: 4 });
  assert.equal(game.tick, 6n);
  assert.equal(game.maps.units.get(1n)?.name, "moved-hero");
  assert.deepEqual(gotEvents, ["ack-move"]);
  game.close();

  // 2. Live close code 4004 over real WebSocket
  const outdated = connectGame({
    url: wsUrl,
    devPlayer: "outdated",
    reconnect: true,
    reconnectDelayMs: 5,
  });
  const ends: StreamEnd[] = [];
  outdated.onEnd((e) => ends.push(e));

  await assert.rejects(outdated.ready, (err: unknown) => {
    assert.ok(err instanceof SessionEndError);
    assert.equal(err.end.kind, "update_required");
    assert.equal(err.end.code, CLOSE_UPDATE_REQUIRED);
    return true;
  });
  assert.equal(ends.length, 1);
  assert.equal(ends[0].kind, "update_required");
});
