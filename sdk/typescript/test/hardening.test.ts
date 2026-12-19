import assert from "node:assert/strict";
import test from "node:test";
import {
  HELLO_OK,
  MsgPackWriter,
  openShard,
  type Codec,
  type Transport,
  type TransportHandlers,
} from "@argus-labs/world";

class ScriptedTransport implements Transport {
  handlers?: TransportHandlers;
  closedCodes: Array<number | undefined> = [];

  connect(_url: string, handlers: TransportHandlers): void {
    this.handlers = handlers;
    queueMicrotask(() => handlers.onOpen());
  }

  send(_data: Uint8Array): void {}

  close(code?: number, _reason?: string): void {
    this.closedCodes.push(code);
  }

  push(frame: Uint8Array): void {
    this.handlers?.onMessage(frame);
  }
}

test("TS session isolates throwing listeners and skips unknown server frame kinds", async () => {
  const tr = new ScriptedTransport();
  const codecInt: Codec<number> = {
    read: (r) => r.readInt(),
    write: (w, v) => w.writeInt(v),
  };

  const game = openShard(
    {
      url: "ws://localhost/ws",
      transport: tr,
      reconnect: false,
    },
    {
      protocolVersion: 4,
      schemaHash: "hash-ts",
      schemaRevision: 1n,
      acceptedHashes: [],
    },
    (s) => ({
      evA: s.event<number>(101, "evA", codecInt),
      evB: s.event<number>(102, "evB", codecInt),
    }),
  );

  const seenB: number[] = [];
  game.evA.on(() => {
    throw new Error("user listener crash");
  });
  game.evB.on((v) => seenB.push(v));

  await new Promise((r) => setTimeout(r, 10));

  // ServerHello with extra trailing envelope element
  const w = new MsgPackWriter();
  w.writeArrayHeader(3);
  w.writeUint(1);
  w.writeArrayHeader(6);
  w.writeUint(HELLO_OK);
  w.writeString("hash-ts");
  w.writeUint64(1n);
  w.writeUint(20);
  w.writeString("s1");
  w.writeString("");
  w.writeString("extra");
  tr.push(w.toUint8Array());

  // Unknown server frame kind 77 must be skipped cleanly
  w.reset();
  w.writeArrayHeader(2);
  w.writeUint(77);
  w.writeString("future-frame");
  tr.push(w.toUint8Array());

  // Baseline
  w.reset();
  w.writeArrayHeader(2);
  w.writeUint(2);
  w.writeArrayHeader(5);
  w.writeUint64(0n);
  w.writeBool(false);
  w.writeArrayHeader(0);
  w.writeArrayHeader(0);
  w.writeArrayHeader(0);
  tr.push(w.toUint8Array());

  await game.ready;

  // Tick with evA (throws) and evB (must still be delivered, session stays connected)
  const pw = new MsgPackWriter();
  pw.writeInt(1);
  const pA = pw.toUint8Array();
  pw.reset();
  pw.writeInt(99);
  const pB = pw.toUint8Array();

  const sw = new MsgPackWriter();
  sw.writeArrayHeader(4);
  sw.writeArrayHeader(0);
  sw.writeArrayHeader(0);
  sw.writeArrayHeader(0);
  sw.writeArrayHeader(2);
  sw.writeArrayHeader(3);
  sw.writeUint(0);
  sw.writeUint(101);
  sw.writeBytes(pA);
  sw.writeArrayHeader(3);
  sw.writeUint(1);
  sw.writeUint(102);
  sw.writeBytes(pB);

  w.reset();
  w.writeArrayHeader(2);
  w.writeUint(3);
  w.writeArrayHeader(4);
  w.writeUint64(1n);
  w.writeBool(false);
  w.writeBytes(sw.toUint8Array());
  w.writeBytes(new Uint8Array(0));
  tr.push(w.toUint8Array());

  await new Promise((r) => setTimeout(r, 15));

  assert.equal(game.status, "connected");
  assert.deepEqual(seenB, [99]);
  game.close();
  assert.deepEqual(tr.closedCodes, [1000]);
});
