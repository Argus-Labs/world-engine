/// <reference lib="es2024.promise" />
import assert from "node:assert/strict";
import test, { type TestContext } from "node:test";
import { create, fromBinary, toBinary, type MessageInitShape } from "@bufbuild/protobuf";
import { base64Encode } from "@bufbuild/protobuf/wire";
import { FileDescriptorProtoSchema } from "@bufbuild/protobuf/wkt";
import { encodeEnvelope } from "@connectrpc/connect/protocol";
import { openShard, type ConnectOptions } from "@argus-labs/world";
import {
  CommandSchema,
  file_worldengine_world_v2_frame as file,
  GoodbyeReason,
  HelloStatus,
  ReplyCode,
  ServerMessageSchema,
  type Command,
} from "../src/proto/worldengine/world/v2/frame_pb.js";
import {
  SendRequestSchema,
  SubscribeRequestSchema,
  type SubscribeRequest,
} from "../src/proto/worldengine/world/v2/session_pb.js";

const schema = {
  protocolEpoch: 1,
  schemaHash: "AQ==",
  limits: { [CommandSchema.typeName]: { 2: { bits: 8 }, 3: { bytes: 2 } } },
  descriptor: base64Encode(toBinary(FileDescriptorProtoSchema, file.proto)),
};

function connect(options: ConnectOptions) {
  return openShard({ baseUrl: "http://localhost", ...options }, schema, (session) => ({
    send: session.command<Command>(1, file.messages.indexOf(CommandSchema)),
  }));
}

type Hello = { epoch: bigint; token: number[] };

// Use Connect's real serialization, including the distinction between
// the streaming Subscribe request and the unary Send batches.
function server(t: TestContext, ...hellos: (Hello | undefined)[]) {
  let stream: ReadableStreamDefaultController<Uint8Array>;
  const headers: (string | null)[] = [];
  const requests: SubscribeRequest[] = [];
  let sent = Promise.withResolvers<bigint[]>();
  const emit = (kind: MessageInitShape<typeof ServerMessageSchema>["kind"]) => {
    stream.enqueue(encodeEnvelope(0, toBinary(ServerMessageSchema, create(ServerMessageSchema, { kind }))));
  };

  t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
    headers.push(new Headers(init.headers).get("Authorization"));
    const bytes = new Uint8Array(await new Response(init.body).arrayBuffer());
    if (url.endsWith("/Send")) {
      const req = fromBinary(SendRequestSchema, bytes);
      sent.resolve(req.commands.map((cmd) => cmd.seq));
      return new Response(null, { headers: { "Content-Type": "application/proto" } });
    }
    requests.push(fromBinary(SubscribeRequestSchema, bytes.subarray(5)));
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        stream = controller;
        init.signal?.addEventListener("abort", () => controller.error(init.signal?.reason), { once: true });
        const next = hellos.shift();
        if (!next) return;
        emit({
          case: "hello",
          value: {
            status: HelloStatus.OK,
            protocolEpoch: 1,
            streamEpoch: next.epoch,
            reconnectToken: Uint8Array.from(next.token),
            tickRate: 20,
          },
        });
        emit({ case: "baseline", value: { tick: 5n } });
      },
    });
    return new Response(body, { headers: { "Content-Type": "application/connect+proto" } });
  });
  return {
    requests,
    headers,
    async batch() {
      const result = await sent.promise;
      sent = Promise.withResolvers<bigint[]>();
      return result;
    },
    interrupt(reason = GoodbyeReason.STOPPING) {
      emit({ case: "goodbye", value: { reason } });
    },
    reply(seq: bigint, tick = 6n) {
      emit({ case: "tick", value: { tick, replies: [{ seq, code: ReplyCode.OK }] } });
    },
  };
}

for (const [description, token, epoch, next, replay] of [
  ["same epoch and empty tokens", [], 1n, [], true],
  ["same epoch and retained token", [1], 1n, [1], true],
  ["new epoch and empty tokens", [], 2n, [], false],
  ["same epoch and new token", [1], 1n, [2], false],
  ["new epoch and retained token", [1], 2n, [1], true],
  ["new epoch and new token", [1], 2n, [2], false],
] as const) {
  test(description, { timeout: 4000 }, async (t) => {
    const shard = server(t, { epoch: 1n, token: [...token] }, { epoch, token: [...next] });
    const resumed = Promise.withResolvers<void>();
    const resets: boolean[] = [];
    const game = await connect({
      devPlayer: "lee",
      signal: t.signal,
      reconnect: true,
      onFrame: (_, reset) => {
        resets.push(reset);
        if (resets.length === 2) resumed.resolve();
      },
    });
    const pending = game.send({});
    const answered = replay ? pending : assert.rejects(pending, /outcome is unknown/);
    assert.deepEqual(await shard.batch(), [1n]);
    shard.interrupt();
    await resumed.promise;
    assert.deepEqual(resets, [false, epoch !== 1n]);
    assert.equal(shard.requests[1].hello?.streamEpoch, 1n);
    assert.deepEqual(Array.from(shard.requests[1].hello?.reconnectToken ?? []), token);
    if (replay) {
      assert.deepEqual(await shard.batch(), [1n]);
      shard.reply(1n);
    }
    await answered;
    const command = game.send({});
    const seq = replay ? 2n : 1n;
    assert.deepEqual(await shard.batch(), [seq]);
    shard.reply(seq, 7n);
    await command;
    game.close();
    assert.equal(await game.closed, undefined);
  });
}

test(
  "subscriptions, command batches and retries ask for the current game token",
  { timeout: 3000 },
  async (t) => {
    const hello = { epoch: 1n, token: [1] };
    const shard = server(t, hello, hello);
    const signals: AbortSignal[] = [];
    const game = await connect({
      signal: t.signal,
      reconnect: true,
      gameToken: async (signal) => {
        signals.push(signal);
        return "test-" + signals.length;
      },
    });
    const done = Promise.all([game.send({}), game.send({})]);
    assert.deepEqual(await shard.batch(), [1n, 2n]);
    shard.interrupt();
    assert.deepEqual(await shard.batch(), [1n, 2n]);
    shard.reply(2n);
    shard.reply(1n, 7n);
    await done;
    assert.deepEqual(shard.headers, ["Bearer test-1", "Bearer test-2", "Bearer test-3", "Bearer test-4"]);
    assert.ok(signals[0].aborted);
    assert.equal(signals[2].aborted, false);
    game.close();
    assert.ok(signals.every((signal) => signal.aborted));
  },
);

test("retries count timed-out subscriptions and start over with a new token", { timeout: 5000 }, async (t) => {
  const one = { epoch: 1n, token: [1] };
  const two = { epoch: 2n, token: [2] };
  const shard = server(t, one, undefined, { ...one, epoch: 2n }, two, two);
  let ready = Promise.withResolvers<void>();
  const game = await connect({
    devPlayer: "lee",
    reconnect: true,
    requestTimeoutMs: 100,
    signal: t.signal,
    onStatus: (status) => {
      if (status === "connected") ready.resolve();
    },
  });
  for (let i = 0; i < 3; i++) {
    ready = Promise.withResolvers<void>();
    shard.interrupt();
    await ready.promise;
  }
  assert.deepEqual(shard.requests.map((r) => r.hello?.reconnectAttempt), [0n, 1n, 2n, 3n, 1n]);
  game.close();
});

test("a replaced player never starts a reconnect loop", { timeout: 2000 }, async (t) => {
  const shard = server(t, { epoch: 1n, token: [1] });
  const game = await connect({ devPlayer: "lee", reconnect: true, signal: t.signal });
  const pending = assert.rejects(game.send({}), /REPLACED/);
  await shard.batch();
  shard.interrupt(GoodbyeReason.REPLACED);
  assert.match((await game.closed)?.message ?? "", /REPLACED/);
  await pending;
  assert.equal(shard.requests.length, 1);
});

test(
  "the handshake deadline covers an open response with no baseline and a stalled provider",
  { timeout: 2000 },
  async (t) => {
    const shard = server(t);
    for (const requestTimeoutMs of [-1, 0.5, NaN, Infinity, 2 ** 31]) {
      await assert.rejects(connect({ devPlayer: "test", requestTimeoutMs }), /requestTimeoutMs/);
    }
    await assert.rejects(connect({ gameToken: async () => "", requestTimeoutMs: 100 }), /game token/);
    await assert.rejects(
      connect({ gameToken: () => new Promise<string>(() => {}), requestTimeoutMs: 20 }),
      /timed out/,
    );
    assert.equal(shard.requests.length, 0);
    await assert.rejects(connect({ gameToken: "test", requestTimeoutMs: 20 }), /timed out/);
    assert.equal(shard.requests.length, 1);
  },
);

test("idle play has no deadline, a stalled Send ends the wait for a reply", { timeout: 2000 }, async (t) => {
  server(t, { epoch: 1n, token: [1] });
  let initial = true;
  const game = await connect({
    signal: t.signal,
    requestTimeoutMs: 50,
    gameToken: () => {
      if (!initial) return new Promise<string>(() => {});
      initial = false;
      return "test";
    },
  });
  await new Promise((resolve) => setTimeout(resolve, 90));
  await assert.rejects(game.send({}), /timed out/);
  assert.match((await game.closed)?.message ?? "", /timed out/);
});

test(
  "cancelling a token request prevents late data from reopening the session",
  { timeout: 2000 },
  async (t) => {
    const shard = server(t, { epoch: 1n, token: [1] });
    const controller = new AbortController();
    const token = Promise.withResolvers<string>();
    const ready = connect({ signal: controller.signal, requestTimeoutMs: 0, gameToken: () => token.promise });
    controller.abort();
    await assert.rejects(ready, /cancelled/);
    token.resolve("test");
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(shard.requests.length, 0);
  },
);

test("invalid command fields consume no sequence number", { timeout: 2000 }, async (t) => {
  const shard = server(t, { epoch: 1n, token: [1] });
  const game = await connect({ devPlayer: "test", signal: t.signal });
  await assert.rejects(game.send({ typeId: 256 }), /Command.type_id exceeds 8 bits/);
  await assert.rejects(
    game.send({ payload: new Uint8Array(1) }),
    /Command.payload expects a byte array of length 2/,
  );
  const good = game.send({ typeId: 255, payload: new Uint8Array(2) });
  assert.deepEqual(await shard.batch(), [1n]);
  shard.reply(1n);
  await good;
  game.close();
});

test("a replaced link drops transient input while replaying ordinary actions", { timeout: 4000 }, async t => {
  const shard = server(t, { epoch: 1n, token: [1] }, { epoch: 1n, token: [1] });
  const game = await connect({ devPlayer: "lee", signal: t.signal, reconnect: true });
  t.after(game.close);
  const input = assert.rejects(game.send({}, { retryOnReconnect: false }), /expired/);
  const action = game.send({});
  assert.deepEqual(await shard.batch(), [1n, 2n]);
  shard.interrupt();
  await input;
  assert.deepEqual(await shard.batch(), [2n]);
  shard.reply(2n);
  await action;
  assert.equal(game.pendingCommands, 0);
  assert.ok(game.clock.commandLatencyMs > 0);
});

test("a successful upload cannot leave a command hanging on a silent subscription", { timeout: 2000 }, async t => {
  const shard = server(t, { epoch: 1n, token: [1] });
  const game = await connect({ devPlayer: "lee", signal: t.signal, requestTimeoutMs: 70 });
  t.after(game.close);
  const lost = assert.rejects(game.send({}), /timed out/);
  assert.deepEqual(await shard.batch(), [1n]);
  // Unrelated replies show the link is open but can't retire or extend this command.
  const newer = game.send({});
  assert.deepEqual(await shard.batch(), [2n]);
  shard.reply(2n);
  await newer;
  await lost;
  assert.equal(game.pendingCommands, 0);
  assert.match((await game.closed)?.message ?? "", /timed out/);
});

test("a missing reply reconnects, expires controls and replays the original action once", { timeout: 3000 }, async t => {
  const hello = { epoch: 1n, token: [1] };
  const shard = server(t, hello, hello);
  const game = await connect({ devPlayer: "lee", signal: t.signal, requestTimeoutMs: 80, reconnect: true });
  t.after(game.close);
  const control = assert.rejects(game.send({}, { retryOnReconnect: false }), /expired/);
  const action = game.send({});
  assert.deepEqual(await shard.batch(), [1n, 2n]);
  await control;
  assert.deepEqual(await shard.batch(), [2n]);
  shard.reply(2n);
  await action;
  await new Promise(resolve => setTimeout(resolve, 150));
  assert.equal(game.pendingCommands, 0);
  assert.equal(shard.requests.length, 2);
});

test("an isolated drop retries immediately, flapping streams back off and stop", { timeout: 4000 }, async t => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const flush = () => new Promise<void>(resolve => setImmediate(resolve));
  const hello = { epoch: 1n, token: [1] };
  const shard = server(t, ...Array.from({ length: 8 }, () => hello));
  const game = await connect({ devPlayer: "lee", reconnect: true, signal: t.signal, requestTimeoutMs: 0 });
  t.after(game.close);
  // No time passes while the first reconnection finishes.
  shard.interrupt();
  await flush();
  assert.equal(shard.requests.length, 2);
  for (let retry = 0; retry < 5; retry++) {
    shard.interrupt();
    await flush();
    t.mock.timers.tick(250 * 2 ** retry - 1);
    await flush();
    assert.equal(shard.requests.length, 2 + retry);
    t.mock.timers.tick(1);
    await flush();
    assert.equal(shard.requests.length, 3 + retry);
  }
  shard.interrupt();
  assert.match((await game.closed)?.message ?? "", /STOPPING/);
  assert.equal(shard.requests.length, 7);
});
