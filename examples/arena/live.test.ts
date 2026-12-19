import assert from "node:assert/strict";
import test from "node:test";
import { setTimeout as wait } from "node:timers/promises";
import { Prediction } from "@argus-labs/world";
import { createServer } from "vite";
import { connect } from "./client/threejs/generated/game.gen.ts";
import { network } from "../tools/network.ts";
import { sessionProxy } from "../tools/proxy.ts";
import { startShard } from "../tools/shard.ts";

async function until(condition: () => boolean) {
  for (let n = 0; n < 200 && !condition(); n++) await wait(20);
  assert.ok(condition());
}

test("two seats, one winner, visibility, delayed input and reconnection", { timeout: 30000 }, async (t) => {
  const shard = await startShard("arena");
  t.after(() => shard.close());
  const link = await network(shard.baseUrl, { delay: 50, jitter: 9, seed: 7 });
  t.after(() => link.close());
  const vite = await createServer({
    configFile: false,
    logLevel: "silent",
    appType: "custom",
    optimizeDeps: { noDiscovery: true },
    server: { host: "127.0.0.1", port: 0, proxy: sessionProxy(link.baseUrl), watch: null, hmr: false },
  });
  await vite.listen();
  t.after(() => vite.close());
  const address = vite.httpServer?.address();
  assert.ok(address && typeof address === "object");

  const statuses: string[] = [];
  const left = connect({
    devPlayer: "left",
    url: "ws://127.0.0.1:" + address.port + "/ws",
    reconnect: true,
    reconnectDelayMs: 50,
  });
  left.onStatus((s) => statuses.push(s));
  t.after(() => left.close());
  const right = connect({ devPlayer: "right", url: shard.wsUrl });
  t.after(() => right.close());
  await Promise.all([left.ready, right.ready]);

  await left.commands.gameJoin({});
  await right.commands.gameJoin({});
  const id = left.playerVars.gameLocal.get()?.id;
  assert.ok(id !== undefined);
  const x = () => left.maps.gameRacer.get(id)!.x;
  await until(() => left.maps.gameRacer.size === 2 && right.maps.gameRacer.size === 2);
  assert.equal(x(), -3);
  assert.notEqual(right.playerVars.gameLocal.get()?.id, id);

  const movement = new Prediction<number, number>(
    (direction) => left.commands.gameMove({ direction }),
    (curr, d) => curr + d,
  );
  const first = movement.submit(left.tick, -1);
  await wait(16);
  assert.equal(x(), -3);
  assert.equal(movement.sample(x()), -4);
  await first;
  assert.equal(movement.sample(x()), -4);

  await movement.submit(left.tick, 1);
  await Promise.all([1, 2].map(() => movement.submit(left.tick, 1)));
  await Promise.all([1, 2].map(() => right.commands.gameMove({ direction: -1 })));
  await right.commands.gameMove({ direction: -1 });
  const blocked = movement.submit(left.tick, 1);
  assert.equal(movement.sample(x()), 0);
  await assert.rejects(blocked, /blocked/);
  assert.equal(movement.sample(x()), -1);
  assert.equal(left.vars.gamePrize.get()?.winner, 1);
  assert.equal(right.vars.gamePrize.get()?.winner, 1);

  link.disconnect();
  await until(() => statuses.includes("reconnecting") && statuses.at(-1) === "connected");
  assert.equal(x(), -1);
  assert.equal(left.vars.gamePrize.get()?.winner, 1);
});
