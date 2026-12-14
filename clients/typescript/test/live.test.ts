import assert from "node:assert/strict";
import { createServer, request } from "node:http";
import { once } from "node:events";
import test from "node:test";
import { CommandError, ReplyCode } from "@argus-labs/world";
import { connect } from "../arcade/game.gen.ts";
import { startShard } from "../shard.ts";

test("two browser clients on a real shard", { timeout: 30000 }, async (t) => {
  const shard = await startShard();
  t.after(() => shard.close());
  const join = (devPlayer: string) =>
    connect({ baseUrl: shard.baseUrl, devPlayer, reconnect: true, signal: t.signal });
  const alice = await join("alice");
  const bob = await join("bob");
  t.after(() => {
    alice.close();
    bob.close();
  });
  await alice.commands.Play({ Puzzle: true });
  const board = alice.tables.Garden;
  assert.equal(alice.tickRate, 20);
  assert.equal(board.first()?.Moves, 0);
  assert.equal(bob.tables.Garden.size, 0);
  await assert.rejects(
    alice.commands.Tap({ Cell: 9 }),
    (error) => error instanceof CommandError && error.code === ReplyCode.REJECTED,
  );
  assert.equal(board.first()?.Moves, 0);

  await Promise.all([0, 4, 6, 7].map((Cell) => alice.commands.Tap({ Cell })));
  assert.equal(board.first()?.Bloom, 511);
  assert.equal(board.only()?.Moves, 4);
  const player = board.keys().next().value;
  assert.ok(player);
  await Promise.all([alice.commands.Play({ Puzzle: false }), alice.commands.Steer({ Direction: -1 })]);
  assert.equal(board.size, 0);
  assert.equal(alice.tables.Flight.size, 1);
  assert.equal(alice.tables.Flight.has(player), true);
  assert.equal(bob.tables.Flight.size, 0);
  let caught = false;
  const unsubscribe = alice.events.Gate((event) => {
    caught = event.Caught;
  });
  assert.equal(alice.tables.Flight.first()?.Lane, -1);
  for (let i = 0; i < 80 && !caught; i++) await new Promise((resolve) => setTimeout(resolve, 50));
  assert.ok(caught);
  unsubscribe();
  assert.equal(alice.tables.Flight.first()?.Score, 1);
  const replacement = await join("bob");
  t.after(() => replacement.close());
  assert.ok((await bob.closed) instanceof Error);
  await assert.rejects(bob.commands.Play({ Puzzle: true }));
  const waiting = alice.commands.Steer({ Direction: 1 });
  alice.close();
  await assert.rejects(waiting, /closed/);
  assert.equal(await alice.closed, undefined);
});

// Cut the streaming response after a Tap reaches the shard, before delivering
// the frame that acknowledges it. The client must replay the same sequence.
test("a dropped reply recovers the board and completes a move once", { timeout: 30000 }, async (t) => {
  const shard = await startShard();
  t.after(() => shard.close());
  let sever = false;
  let sends = 0;
  const proxy = createServer((req, res) => {
    const subscription = req.url?.endsWith("/Subscribe");
    if (!subscription) sends++;
    const upstream = request(
      shard.baseUrl + req.url,
      { headers: req.headers, method: req.method },
      (response) => {
        res.writeHead(response.statusCode ?? 500, response.headers);
        response.on("data", (chunk) => {
          if (subscription && sever && sends >= 2) {
            sever = false;
            res.destroy();
          } else res.write(chunk);
        });
        response.on("end", () => res.end());
        response.on("error", () => res.destroy());
      },
    );
    upstream.on("error", () => res.destroy());
    res.on("close", () => upstream.destroy());
    req.pipe(upstream);
  });
  proxy.listen(0, "127.0.0.1");
  await once(proxy, "listening");
  t.after(() => {
    proxy.closeAllConnections();
    proxy.close();
  });
  const address = proxy.address();
  assert.ok(address && typeof address === "object");
  const statuses: string[] = [];
  const game = await connect({
    baseUrl: "http://127.0.0.1:" + address.port,
    devPlayer: "lee",
    signal: t.signal,
    reconnect: true,
    onStatus: (value) => statuses.push(value),
  });
  t.after(() => game.close());
  await game.commands.Play({ Puzzle: true });
  const table = game.tables.Garden;
  const id = table.keys().next().value;
  sever = true;
  await game.commands.Tap({ Cell: 0 });
  assert.deepEqual(statuses, ["connected", "reconnecting", "connected"]);
  assert.equal(sends, 3);
  assert.equal(table.keys().next().value, id);
  assert.equal(table.only()?.Moves, 1);
  await game.commands.Tap({ Cell: 1 });
  assert.equal(table.only()?.Moves, 2);
});
