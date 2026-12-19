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
    const host = connect({
      devPlayer: "sun",
      url: proxy.wsUrl,
      reconnect: true,
      reconnectDelayMs: 50,
    });
    host.onStatus((s) => states.push(s));
    t.after(() => host.close());
    const guest = connect({ devPlayer: "sea", url: shard.wsUrl });
    t.after(() => guest.close());
    await Promise.all([host.ready, guest.ready]);

    await host.commands.gameJoin({});
    await guest.commands.gameJoin({});
    await until(() => host.maps.gameSkiff.size === 2, "second boat missing");

    const errors: number[] = [];
    const driver = pilot(host, (a, b) => errors.push(Math.hypot(a.x - b.x, a.z - b.z)));
    const seat = driver.advance(0);
    const id = driver.entity;
    assert.ok(seat && id !== undefined);
    assert.equal(host.playerVars.gameHelm.get()?.boatID, id);
    assert.notEqual(guest.playerVars.gameHelm.get()?.boatID, id);

    const course = () => host.vars.gameCourse.get()!;
    assert.equal(course().goal, 8);
    const pickups: number[] = [];
    guest.events.gamePickup.on((value) => pickups.push(value.seat));

    for (let frame = 0; frame < 75; frame++) {
      const next = driver.state;
      assert.ok(next);
      const dx = course().x - next.x,
        dz = course().z - next.z;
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
        `Final input stalled, pending ${driver.pending}, through ${driver.confirmed}, wire ${host.pendingCommands}, last error ${driver.lastSendError}, updates ${states.join(",")}, cursor ${host.playerVars.gameHelm.get()?.cursor.through}`,
    );
    assert.equal(driver.state?.x, host.maps.gameSkiff.get(id)?.x);
    assert.equal(driver.state?.z, host.maps.gameSkiff.get(id)?.z);
    assert.ok(errors.length > 0 && errors.every((error) => error === 0), JSON.stringify(errors));

    await until(() => {
      const pose = host.maps.gameSkiff.get(id);
      return !!pose && Math.hypot(course().x - pose.x, course().z - pose.z) < 160;
    }, "did not reach the moving gate");
    await host.commands.gameCollect({ round: course().round, gate: 0, viewed: host.tick });
    await until(() => guest.vars.gameCourse.get()?.reached === 1, "pickup not shared");
    assert.deepEqual(pickups, [seat.seat]);
    await assert.rejects(
      guest.commands.gameCollect({ round: course().round, gate: 0, viewed: guest.tick }),
      /gate closed/,
    );

    proxy.disconnect();
    await until(() => states.includes("reconnecting"), "expected disconnect");
    const offline = driver.advance(0);
    assert.equal(driver.advance(5, steer(-1, 0)), offline);
    await until(() => states.at(-1) === "connected", "seat did not resume");
    assert.equal(driver.advance(0)?.score, 1);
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
    await until(() => host.maps.gameSkiff.get(id)?.x === guest.maps.gameSkiff.get(id)?.x, "peer pose diverged");
    assert.equal(host.vars.gameCourse.get()?.reached, 1);
    assert.ok(host.clock.commandLatencyMs > 0);
  },
);
