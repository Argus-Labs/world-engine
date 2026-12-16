import assert from "node:assert/strict";
import test from "node:test";
import { setTimeout as wait } from "node:timers/promises";
import { connect } from "./client/threejs/generated/game.gen.ts";
import { pilot, steer } from "./client/threejs/pilot.ts";
import { network } from "../tools/network.ts";
import { startShard } from "../tools/shard.ts";

async function until(predicate: () => boolean, message: string | (() => string)) {
  for (let i = 0; i < 200 && !predicate(); i++) await wait(25);
  assert.ok(predicate(), typeof message === "string" ? message : message());
}

test(
  "two boats share a pickup through delay, jitter, lost controls and a reconnect",
  { timeout: 45_000 },
  async (t) => {
    const shard = await startShard("wake");
    t.after(shard.close);
    const proxy = await network(shard.baseUrl, { delay: 55, jitter: 35, seed: 22 });
    t.after(proxy.close);
    const states: string[] = [];
    const host = await connect({
      devPlayer: "sun",
      baseUrl: proxy.baseUrl,
      reconnect: true,
      onStatus: (s) => states.push(s),
    });
    t.after(host.close);
    void host.closed.then((reason) => {
      if (reason) states.push(reason.message);
    });
    const guest = await connect({ devPlayer: "sea", baseUrl: shard.baseUrl });
    t.after(guest.close);
    await host.commands.Join({});
    await guest.commands.Join({});
    await until(() => host.tables.Skiff.size === 2, "second boat missing");
    const errors: number[] = [];
    const driver = pilot(host, (a, b) => errors.push(Math.hypot(a.X - b.X, a.Z - b.Z)));
    const seat = driver.advance(0);
    const id = driver.entity;
    assert.ok(seat && id !== undefined);
    assert.equal(host.tables.Helm.size, 1);
    assert.equal(guest.tables.Helm.has(id), false);
    const course = host.singletons.Course;
    assert.equal(course().Goal, 8);
    const pickups: number[] = [];
    guest.events.Pickup((value) => pickups.push(value.Seat));
    for (let frame = 0; frame < 75; frame++) {
      const next = driver.state;
      assert.ok(next);
      const dx = course().X - next.X,
        dz = course().Z - next.Z;
      if (Math.hypot(dx, dz) < 80) break;
      driver.advance(0.05, steer(dx, dz, frame < 6));
      await wait(50);
    }
    for (let i = 0; i < 5; ++i) {
      driver.advance(0.05, steer(0, 0));
      await wait(50);
    }
    await until(
      () => {
        driver.advance(0);
        return !driver.pending;
      },
      () =>
        `Final input stalled, pending ${driver.pending}, through ${driver.confirmed}, wire ${host.pendingCommands}, sends ${proxy.sends}, last error ${driver.lastSendError}, updates ${states.join(",")}, cursor ${host.tables.Helm.only()?.Cursor?.Through}`,
    );
    assert.equal(driver.state?.X, host.tables.Skiff.get(id)?.X);
    assert.equal(driver.state?.Z, host.tables.Skiff.get(id)?.Z);
    assert.ok(errors.length > 0 && errors.every((error) => error === 0), JSON.stringify(errors));
    await until(() => {
      const pose = host.tables.Skiff.get(id);
      return !!pose && Math.hypot(course().X - pose.X, course().Z - pose.Z) < 160;
    }, "did not reach the moving gate");
    await host.commands.Collect({ Round: course().Round, Gate: 0, Viewed: host.tick });
    await until(() => guest.singletons.Course().Reached === 1, "pickup not shared");
    assert.deepEqual(pickups, [seat.Seat]);
    await assert.rejects(
      guest.commands.Collect({ Round: course().Round, Gate: 0, Viewed: guest.tick }),
      /gate closed/,
    );
    proxy.dropAfterNextSend();
    driver.advance(0.05, steer(1, 0));
    await until(() => states.at(-1) === "reconnecting", "expected disconnect");
    const offline = driver.advance(0);
    assert.equal(driver.advance(5, steer(-1, 0)), offline);
    await until(() => states.at(-1) === "connected", "seat did not resume");
    assert.equal(driver.advance(0)?.Score, 1);
    assert.equal(driver.entity, id);
    assert.equal(driver.pending, 0);
    driver.advance(0.05, steer(0, 0));
    await until(
      () => {
        driver.advance(0);
        return !driver.pending;
      },
      () => `Post-rejoin input did not drain, updates ${states.join(",")}, error ${driver.lastSendError}`,
    );
    await until(() => host.tables.Skiff.get(id)?.X === guest.tables.Skiff.get(id)?.X, "peer pose diverged");
    assert.equal(host.singletons.Course().Reached, 1);
    assert.ok(host.clock.commandLatencyMs > 0);
  },
);
