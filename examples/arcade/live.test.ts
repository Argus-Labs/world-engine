import assert from "node:assert/strict";
import test from "node:test";
import { setTimeout as wait } from "node:timers/promises";
import { CommandError, type StreamEnd } from "@argus-labs/world";
import { connect } from "./client/threejs/generated/game.gen.ts";
import { network } from "../tools/network.ts";
import { startShard } from "../tools/shard.ts";
import { loadArcade } from "./load.ts";

test("the load run accounts for every scheduled input", { timeout: 30000 }, async (t) => {
  const shard = await startShard("arcade");
  t.after(() => shard.close());
  const result = await loadArcade(4, 2, (i) => ({
    url: shard.wsUrl,
    devPlayer: "load-" + i,
    signal: t.signal,
  }));
  assert.equal(result.commands + result.missed, 4 * 2 * 5);
  assert.ok(result.commands >= 4);
  assert.ok(result.latencyMs.p50 > 0);
  assert.ok(result.latencyMs.p99 >= result.latencyMs.p50);
});

test("two browser clients on a real shard", { timeout: 30000 }, async (t) => {
  const shard = await startShard("arcade");
  t.after(() => shard.close());
  const join = async (devPlayer: string) => {
    const g = connect({ url: shard.wsUrl, devPlayer, reconnect: true, signal: t.signal });
    await g.ready;
    return g;
  };
  const alice = await join("alice");
  const bob = await join("bob");
  t.after(() => {
    alice.close();
    bob.close();
  });

  await alice.commands.gamePlay({ puzzle: true });
  const board = alice.playerVars.gameGarden;
  assert.equal(alice.tickRate, 20);
  assert.equal(board.get()?.moves, 0);
  assert.equal(bob.playerVars.gameGarden.has(), false);

  await assert.rejects(
    alice.commands.gameTap({ cell: 9 }),
    (error) => error instanceof CommandError && error.code === "rejected",
  );
  assert.equal(board.get()?.moves, 0);

  await Promise.all([0, 4, 6, 7].map((cell) => alice.commands.gameTap({ cell })));
  assert.equal(board.get()?.bloom, 511);
  assert.equal(board.get()?.moves, 4);

  await Promise.all([alice.commands.gamePlay({ puzzle: false }), alice.commands.gameSteer({ direction: -1 })]);
  assert.equal(board.has(), false);
  assert.equal(alice.playerVars.gameFlight.has(), true);
  assert.equal(bob.playerVars.gameFlight.has(), false);

  let caught = false;
  const unsubscribe = alice.events.gameGate.on((event) => {
    caught = event.caught;
  });
  assert.equal(alice.playerVars.gameFlight.get()?.lane, -1);
  for (let i = 0; i < 80 && !caught; i++) await wait(50);
  assert.ok(caught);
  unsubscribe();
  assert.equal(alice.playerVars.gameFlight.get()?.score, 1);

  // Replacing bob closes the older session with terminal superseded (4001).
  let bobEnd: StreamEnd | undefined;
  bob.onEnd((e) => {
    bobEnd = e;
  });
  const replacement = await join("bob");
  t.after(() => replacement.close());
  for (let i = 0; i < 60 && !bobEnd; i++) await wait(20);
  assert.equal(bobEnd?.kind, "superseded");
  assert.equal(bobEnd?.terminal, true);
  await assert.rejects(bob.commands.gamePlay({ puzzle: true }));

  const waiting = alice.commands.gameSteer({ direction: 1 });
  alice.close();
  await assert.rejects(waiting);
});

test("disconnect and auto-reconnect restores the player board inside grace", { timeout: 30000 }, async (t) => {
  const shard = await startShard("arcade");
  t.after(() => shard.close());
  const proxy = await network(shard.baseUrl);
  t.after(() => proxy.close());
  const statuses: string[] = [];
  const game = connect({
    url: proxy.wsUrl,
    devPlayer: "lee",
    signal: t.signal,
    reconnect: true,
    reconnectDelayMs: 50,
  });
  game.onStatus((value) => statuses.push(value));
  t.after(() => game.close());
  await game.ready;

  await game.commands.gamePlay({ puzzle: true });
  await game.commands.gameTap({ cell: 0 });
  assert.equal(game.playerVars.gameGarden.get()?.moves, 1);

  proxy.disconnect();
  for (let i = 0; i < 100 && !(statuses.includes("reconnecting") && statuses.at(-1) === "connected"); i++) {
    await wait(25);
  }
  assert.ok(statuses.includes("reconnecting"));
  assert.equal(statuses.at(-1), "connected");
  assert.equal(game.playerVars.gameGarden.get()?.moves, 1);

  await game.commands.gameTap({ cell: 1 });
  assert.equal(game.playerVars.gameGarden.get()?.moves, 2);
});
