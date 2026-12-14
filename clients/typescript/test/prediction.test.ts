/// <reference lib="es2024.promise" />
import assert from "node:assert/strict";
import test from "node:test";
import { Prediction } from "@argus-labs/world";

test("prediction replays only pending inputs and ignores old replies after reset", async () => {
  const a = Promise.withResolvers<void>();
  const b = Promise.withResolvers<void>();
  const c = Promise.withResolvers<void>();
  const sends = [a, b, c];
  const movement = new Prediction<number, number>(
    () => sends.shift()!.promise,
    (x, d, t) => x + d * Number(t),
  );
  const first = movement.submit(1n, 1);
  const second = movement.submit(2n, 1);
  assert.equal(movement.sample(0), 3);
  a.reject(new Error("blocked"));
  await assert.rejects(first, /blocked/);
  assert.equal(movement.sample(5), 7);
  movement.reset();
  const third = movement.submit(1n, -1);
  b.resolve();
  await second;
  assert.equal(movement.sample(5), 4);
  c.resolve();
  await third;
  assert.equal(movement.sample(4), 4);
  assert.equal(sends.length, 0);
});
