/// <reference lib="es2024.promise" />
import assert from "node:assert/strict";
import test from "node:test";
import { FixedStepClock, InputStream, type InputFrame } from "@argus-labs/world";

const simulate = (position: number, delta: number) => position + delta;

test("fractional seconds survive rate changes but not an avatar reset", () => {
  const clock = new FixedStepClock();
  assert.equal(clock.advance(.12, .1), 1);
  assert.equal(clock.advance(.02, .04), 1);
  assert.equal(clock.advance(.333, .05), 6);
  assert.ok(Math.abs(clock.alpha - .66) < .0001);
  clock.reset();
  assert.equal(clock.alpha, 0);
  assert.equal(clock.advance(.02, .05), 0);
  for (const delta of [NaN, Infinity, -1]) assert.throws(() => clock.advance(delta, .05), RangeError);
  assert.throws(() => clock.advance(1, 0), RangeError);
});

test("snapshots retire prefixes independently of upload completion", async () => {
  const restored: number[] = [];
  const sent: (readonly InputFrame<number>[])[] = [];
  const stream = new InputStream({
    simulate,
    send: async (batch) => { sent.push(batch); },
    restore: (x) => restored.push(x),
  });
  let x = 0;
  for (const delta of [2, 3, 4]) x = stream.step(x, delta);
  await Promise.resolve();
  assert.equal(x, 9);
  assert.equal(stream.pending.length, 3);
  stream.queueSnapshot(1, 1);
  stream.queueSnapshot(2, 4);
  for (let i = 0; i < 50; i++) stream.queueSnapshot(i % 3, 100);
  assert.deepEqual(stream.reconcile(), { through: 1, state: 8 });
  assert.deepEqual(stream.reconcile(), { through: 2, state: 8 });
  assert.equal(stream.reconcile(), undefined);
  assert.deepEqual(restored, [1, 4]);
  assert.equal(stream.droppedSnapshots, 0);
  stream.updatePending((delta) => delta * 2);
  stream.step(8, 0);
  assert.deepEqual(sent[3], [{ sequence: 3, input: 8 }, { sequence: 4, input: 0 }]);
  assert.deepEqual(sent[2][2], { sequence: 3, input: 4 });
});

test("a stalled client freezes and sends the entire skipped prefix as soon as room returns", async () => {
  const sends: PromiseWithResolvers<void>[] = [];
  const sent: number[][] = [];
  const stream = new InputStream({
    simulate, window: 11,
    send(batch) {
      const done = Promise.withResolvers<void>();
      sends.push(done);
      sent.push(batch.map(({ sequence }) => sequence));
      return done.promise;
    },
  });
  let x = 0;
  for (let i = 0; i < 36; ++i) x = stream.step(x, 1);
  assert.equal(x, 11);
  assert.equal(sent.length, 4);
  sends[2].resolve();
  await sends[2].promise;
  assert.equal(stream.step(x, 0), 11);
  assert.deepEqual(sent[4], [1,2,3,4,5,6,7,8,9,10,11]);
  stream.queueSnapshot(11, 9);
  assert.deepEqual(stream.reconcile(), { through: 11, state: 9 });
  sends[4].resolve();
  await sends[4].promise;
  assert.equal(stream.step(9, 0), 9);
  assert.deepEqual(sent[5], [12]);
  stream.resume(2);
  sends[0].reject(new Error("old stream"));
  await Promise.resolve();
  assert.equal(stream.lastSendError, undefined);
  stream.step(1, 1);
  assert.deepEqual(sent[6], [13]);
  for (const send of sends) send.resolve();
});

test("retry after refusal uses the same sequence until the server confirms", async () => {
  const attempts: number[] = [];
  const refusal = new Error("busy");
  const stream = new InputStream({
    simulate, window: 1,
    send: async ([first]) => {
      attempts.push(first.sequence);
      throw refusal;
    },
  });
  let x = 0;
  for (let i = 0; i < 5; ++i) {
    x = stream.step(x, 1);
    await Promise.resolve();
  }
  assert.equal(x, 1);
  assert.deepEqual(attempts, [1, 1]);
  assert.equal(stream.lastSendError, refusal);
});

test("an authoritative rebase is explicit, bounded and never wraps the cursor", () => {
  const stream = new InputStream({ simulate, send: async () => {} });
  for (let i = 1; i <= 34; ++i) stream.queueSnapshot(i, i);
  assert.equal(stream.droppedSnapshots, 2);
  assert.deepEqual(stream.reconcile(), { state: 3, through: 3 });
  stream.clearSnapshots();
  stream.queueSnapshot(4, 222);
  assert.deepEqual(stream.reconcile(), { state: 222, through: 4 });
  stream.resume(41);
  stream.step(0, 1);
  stream.queueSnapshot(42, 100);
  stream.resume(2);
  assert.equal(stream.reconcile(), undefined);
  assert.equal(stream.confirmed, 2);
  stream.step(50, 1);
  assert.deepEqual(stream.pending, [{ sequence: 43, input: 1 }]);
  stream.discard();
  stream.queueSnapshot(43, 100);
  assert.equal(stream.reconcile(), undefined);
  for (const n of [NaN, -1, 1.5, 2 ** 32]) {
    assert.throws(() => stream.resume(n), RangeError);
    assert.throws(() => stream.queueSnapshot(n, 0), RangeError);
    assert.throws(() => stream.window = n, RangeError);
  }
  stream.resume(0xffffffff);
  assert.throws(() => stream.step(0, 0), /exhausted/);
});

test("release while all sender slots are busy drains without another gameplay step", async () => {
  const blocked = Promise.withResolvers<void>();
  const seen: number[][] = [];
  const input = new InputStream({
    simulate,
    send: batch => {
      seen.push(batch.map(step => step.input));
      return blocked.promise;
    },
  });
  for (const direction of [1, 1, 1, 1, 0]) input.step(0, direction);
  assert.equal(seen.length, 4);
  blocked.resolve();
  await blocked.promise;
  input.queueSnapshot(4, 4);
  assert.deepEqual(input.reconcile(), { through: 4, state: 4 });
  assert.equal(input.reconcile(), undefined);
  assert.deepEqual(seen.at(-1), [0]);
});

test("long render frames send one bounded batch and idle ticks retry only the missing suffix", async () => {
  const sent: number[][] = [];
  const stream = new InputStream({
    simulate, window: 8,
    send: async batch => { sent.push(batch.map(i => i.sequence)); },
  });
  assert.equal(stream.step(0, 3, 200), 24);
  assert.deepEqual(sent, [[1,2,3,4,5,6,7,8]]);
  await Promise.resolve();
  stream.queueSnapshot(6, 18);
  assert.equal(stream.reconcile()?.state, 24);
  stream.idle(3);
  assert.equal(sent.length, 1);
  stream.idle();
  assert.deepEqual(sent.at(-1), [7,8]);
  stream.queueSnapshot(8,24);
  stream.reconcile();
  stream.idle(20);
  assert.equal(sent.length, 2);
  assert.throws(() => stream.step(0,1,-1), RangeError);
  assert.throws(() => stream.idle(NaN), RangeError);
});

test("the first batch after congestion includes the new release", async () => {
  const held = Promise.withResolvers<void>();
  const batches: number[][] = [];
  let blocked = true;
  const stream = new InputStream({
    simulate, uploading: () => blocked,
    send: batch => {
      batches.push(batch.map(step => step.input));
      return held.promise;
    },
  });
  let position = stream.advance(0, 1, 1);
  position = stream.advance(position, 2, 1);
  assert.deepEqual(batches, [[1]]);
  blocked = false;
  position = stream.advance(position, 0, 1);
  assert.equal(position, 3);
  assert.deepEqual(batches, [[1], [1, 2, 0]]);
  held.resolve();
  await held.promise;
  stream.queueSnapshot(3, 3);
  assert.equal(stream.advance(position, undefined, 0), 3);
  assert.equal(stream.pending.length, 0);
});

test("a frame drains corrections before catch-up and survives synchronous send errors", () => {
  const error = new Error("carrier busy");
  const sends: number[][] = [];
  const corrections: number[] = [];
  const stream = new InputStream({
    simulate,
    send: batch => {
      sends.push(batch.map(step => step.sequence));
      if (sends.length === 1) throw error;
      return Promise.resolve();
    },
  });
  assert.equal(stream.advance(0, 1, 6), 6);
  assert.equal(stream.lastSendError, error);
  stream.queueSnapshot(2, 3);
  stream.queueSnapshot(5, 6);
  assert.equal(stream.advance(6, 2, 6, (_, after) => corrections.push(after)), 19);
  assert.deepEqual(corrections, [7, 7]);
  assert.deepEqual(sends, [[1, 2, 3, 4, 5, 6], [6, 7, 8, 9, 10, 11, 12]]);
  assert.throws(() => stream.advance(0, 1, -1), RangeError);
});
