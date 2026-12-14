import assert from "node:assert/strict";
import test from "node:test";
import { setTimeout as wait } from "node:timers/promises";
import { Prediction } from "@argus-labs/world";
import { connect } from "./client/threejs/generated/game.gen.ts";
import { startShard } from "../tools/shard.ts";
import { createServer } from "vite";
import { sessionProxy } from "../tools/proxy.ts";
import { network } from "../tools/network.ts";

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
  const left = await connect({
    devPlayer: "left",
    baseUrl: "http://127.0.0.1:" + address.port,
    reconnect: true,
    onStatus: (s) => statuses.push(s),
  });
  t.after(() => left.close());
  const right = await connect({ devPlayer: "right", baseUrl: shard.baseUrl });
  t.after(() => right.close());
  await left.commands.Join({});
  await right.commands.Join({});
  const id = left.tables.Local.keys().next().value;
  assert.ok(id);
  const x = () => left.tables.Racer.get(id)!.X;
  await until(() => left.tables.Racer.size === 2 && right.tables.Racer.size === 2);
  assert.equal(x(), -3);
  assert.equal(right.tables.Local.has(id), false);
  const movement = new Prediction<number, number>(
    (Direction) => left.commands.Move({ Direction }),
    (x, d) => x + d,
  );
  const first = movement.submit(left.tick, -1);
  await wait(16);
  assert.equal(x(), -3);
  assert.equal(movement.sample(x()), -4);
  await first;
  assert.equal(movement.sample(x()), -4);
  await until(() => left.tables.Racer.size === 1 && right.tables.Racer.size === 1);
  await movement.submit(left.tick, 1);
  await until(() => right.tables.Racer.size === 2);
  await Promise.all([1, 2].map(() => movement.submit(left.tick, 1)));
  await Promise.all([1, 2].map(() => right.commands.Move({ Direction: -1 })));
  await right.commands.Move({ Direction: -1 });
  const blocked = movement.submit(left.tick, 1);
  assert.equal(movement.sample(x()), 0);
  await assert.rejects(blocked, /blocked/);
  assert.equal(movement.sample(x()), -1);
  assert.equal(left.singletons.Prize().Winner, 1);
  assert.equal(right.singletons.Prize().Winner, 1);
  link.disconnect();
  await until(() => statuses.length === 3);
  assert.deepEqual(statuses, ["connected", "reconnecting", "connected"]);
  assert.equal(x(), -1);
  assert.equal(left.singletons.Prize().Winner, 1);
});
