// Run in a clean consumer of the npm archive. Feed the same server messages
// the C# tests read, checking the browser mirror at every complete frame.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { connect } from "./generated/combat.gen.ts";

function frame(hex) {
  const payload = Buffer.from(hex, "hex");
  const header = Buffer.alloc(5);
  header.writeUInt32BE(payload.length, 1);
  return Buffer.concat([header, payload]);
}

function canonical(key, value) {
  if (key === "$typeName") return undefined;
  if (typeof value !== "number") return value;
  const bytes = Buffer.alloc(8);
  bytes.writeDoubleBE(value);
  return "f64:" + bytes.toString("hex");
}

test("synthetic.golden through the installed browser SDK", { timeout: 5000 }, async (t) => {
  const lines = readFileSync("synthetic.golden", "utf8").split("\n");
  const steps = [];
  for (const [index, line] of lines.entries()) {
    if (
      !line ||
      line.startsWith("#") ||
      line.startsWith("want ") ||
      line.startsWith("connect ") ||
      line === "schema synthetic"
    )
      continue;
    assert.match(line, /^recv [0-9a-f]+$/);
    assert.match(lines[index + 1], /^want /);
    steps.push({ bytes: frame(line.slice(5)), expected: JSON.parse(lines[index + 1].slice(5)) });
  }
  const stream = new TransformStream();
  const writer = stream.writable.getWriter();
  t.mock.method(globalThis, "fetch", () =>
    Promise.resolve(
      new Response(stream.readable, {
        headers: { "Content-Type": "application/connect+proto" },
      }),
    ),
  );
  let applied = Promise.withResolvers();
  const ready = connect({
    devPlayer: "test",
    baseUrl: "http://localhost",
    signal: t.signal,
    onFrame: () => applied.resolve(),
  });
  let game;
  let checked = 0;
  const events = [];
  try {
    for (const { bytes, expected } of steps) {
      await writer.write(bytes);
      // A hello and a partial baseline do not publish a frame.
      if (!expected.state.ready) continue;
      game ??= await ready;
      if (!checked)
        game.events.Hit(({ Target }) => events.push('event combat.Hit {"Target":"' + Target + '"}'));
      await applied.promise;
      applied = Promise.withResolvers();
      const tables = {};
      for (const [name, rows] of Object.entries(game.tables)) {
        if (rows.size) tables["combat." + name] = Object.fromEntries(rows);
      }
      const singletons = Object.fromEntries(
        Object.entries(game.singletons).map(([name, read]) => ["combat." + name, read()]),
      );
      const { state, trace } = expected;
      assert.equal(game.tickRate, expected.tickRate);
      checked++;
      assert.equal(game.tick.toString(), state.tick);
      assert.deepEqual(JSON.parse(JSON.stringify({ tables, singletons }, canonical)), {
        tables: state.tables,
        singletons: state.singletons,
      });
      assert.deepEqual(
        events.splice(0),
        trace.filter((item) => item.startsWith("event ")),
      );
    }
    assert.equal(checked, 5);
  } finally {
    game?.close();
    await writer.close();
  }
});
