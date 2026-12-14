// Exercise the installed npm archive with the server messages Go and C# use.
// These checks cover the browser's visible state, event order and stream
// failures. The playable projects test command submission on real servers.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { connect as synthetic } from "./generated/synthetic/combat.gen.ts";
import { connect as shatter } from "./generated/shatter/combat.gen.ts";

function frame(hex, flags = 0) {
  const payload = Buffer.from(hex, "hex");
  const header = Buffer.alloc(5);
  header[0] = flags;
  header.writeUInt32BE(payload.length, 1);
  return Buffer.concat([header, payload]);
}

function streams(name) {
  const lines = readFileSync("corpus/" + name + ".golden", "utf8").split("\n");
  const result = [];
  for (const [i, line] of lines.entries()) {
    const [op, hex = ""] = line.split(" ");
    if (op === "connect") result.push([]);
    if (op !== "recv") continue;
    let next = i + 1;
    while (lines[next].startsWith("send ")) next++;
    assert.match(lines[next], /^want /);
    result.at(-1).push({ bytes: frame(hex), expected: JSON.parse(lines[next].slice(5)) });
  }
  return result;
}

function canonical(floats) {
  return (key, value) => {
    if (key === "$typeName" || key === "$unknown") return undefined;
    if (typeof value === "bigint") return value.toString();
    if (!floats || typeof value !== "number") return value;
    const bytes = Buffer.alloc(8);
    bytes.writeDoubleBE(value);
    return "f64:" + bytes.toString("hex");
  };
}

function state(game, encode) {
  const tables = {};
  for (const [name, rows] of Object.entries(game.tables)) {
    if (rows.size) tables["combat." + name] = Object.fromEntries(rows);
  }
  const singletons = Object.fromEntries(
    Object.entries(game.singletons).map(([name, read]) => ["combat." + name, read()]),
  );
  return JSON.parse(JSON.stringify({ tick: game.tick, tables, singletons }, encode));
}

async function play(t, connect, connections) {
  let stream = new TransformStream();
  let writer = stream.writable.getWriter();
  t.mock.method(globalThis, "fetch", () =>
    Promise.resolve(
      new Response(stream.readable, { headers: { "Content-Type": "application/connect+proto" } }),
    ),
  );
  const encode = canonical(connect === synthetic);
  const events = [];
  const statuses = [];
  let applied = Promise.withResolvers();
  const ready = connect({
    devPlayer: "test",
    baseUrl: "http://localhost",
    signal: t.signal,
    reconnect: connections.length > 1,
    onFrame: (tick) => applied.resolve(tick),
    onStatus: (status) => statuses.push(status),
  });
  const ended = ready.then(
    (game) => game.closed,
    (error) => error,
  );
  let game;
  let last;
  let checked = 0;
  try {
    for (const [index, steps] of connections.entries()) {
      if (index > 0) {
        stream = new TransformStream();
        // Close the previous Connect response and let the real retry logic
        // open the next stream with its existing table handles.
        await writer.write(frame("7b7d", 2));
        await writer.close();
        writer = stream.writable.getWriter();
      }
      for (const { bytes, expected } of steps) {
        await writer.write(bytes);
        if (expected.status === "faulted" || expected.status === "refused") {
          const error = await ended;
          assert.ok(error instanceof Error);
          if (game) assert.deepEqual(state(game, encode), last);
          assert.deepEqual(events, []);
          return expected.status;
        }
        // An unknown message and an incomplete baseline publish no frame.
        if (!expected.trace.some((line) => line === "baseline" || line.startsWith("frame "))) continue;
        const tick = await Promise.race([applied.promise, ended]);
        assert.equal(tick, BigInt(expected.state.tick));
        applied = Promise.withResolvers();
        if (!game) {
          game = await ready;
          for (const [name, listen] of Object.entries(game.events)) {
            listen((event) => events.push("event combat." + name + " " + JSON.stringify(event, encode)));
          }
        }
        const { tables, singletons } = expected.state;
        last = { tick: expected.state.tick, tables, singletons };
        assert.equal(game.tickRate, expected.tickRate);
        assert.deepEqual(state(game, encode), last);
        assert.deepEqual(
          events.splice(0),
          expected.trace.filter((line) => line.startsWith("event ")),
        );
        checked++;
      }
    }
    assert.deepEqual(statuses, [
      "connected",
      ...connections.slice(1).flatMap(() => ["reconnecting", "connected"]),
    ]);
    return checked;
  } finally {
    game?.close();
    await writer.close().catch(() => {});
  }
}

for (const [name, connect, frames] of [
  ["synthetic", synthetic, 5],
  ["shatter", shatter, 10],
  ["shatter-rollback", shatter, 9],
]) {
  test(name + " state and events", { timeout: 5000 }, async (t) => {
    assert.equal(await play(t, connect, streams(name)), frames);
  });
}

for (const name of ["shatter-faults", "shatter-refused"]) {
  for (const [i, messages] of streams(name).entries()) {
    test(name + " stream " + (i + 1), { timeout: 3000 }, async (t) => {
      const result = await play(t, shatter, [messages]);
      const status = messages.at(-1).expected.status;
      if (status === "live") assert.ok(result > 0);
      else assert.equal(result, status);
    });
  }
}
