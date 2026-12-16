import assert from "node:assert/strict";
import test from "node:test";
import { MotionBuffer } from "@argus-labs/world";

function render(poses: MotionBuffer<number>, time: number) {
  const point = poses.sampleAt(time, .05, 4);
  assert.ok(point);
  return point.previous + (point.current - point.previous) * point.alpha;
}

test("late, duplicate and burst samples preserve the source timeline even beyond 2^53", () => {
  const poses = new MotionBuffer<number>();
  assert.equal(poses.sampleAt(0, .05), undefined);
  const start = 2n ** 60n;
  for (let i = 1; i <= 6; i++) poses.track(start + BigInt(i), i, 0);
  poses.track(start + 5n, -10, .01);
  poses.track(start + 6n, 6, .02);
  assert.equal(render(poses, 0), 2);
  assert.equal(render(poses, .025), 2.5);
  assert.equal(render(poses, 1), 6);
  poses.clear();
  poses.track(1n, 42, 2);
  assert.equal(render(poses, 2), 42);
});

test("a stationary gap does not cost the first resumed step an extra second", () => {
  const poses = new MotionBuffer<number>();
  poses.track(1n, 1, 0);
  poses.track(2n, 2, .05);
  assert.equal(render(poses, .2), 2);
  poses.track(22n, 3, 1.05);
  assert.equal(render(poses, 1.05), 2);
  assert.ok(Math.abs(render(poses, 1.075) - 2.5) < .001);
  assert.equal(render(poses, 1.2), 3);
});

test("polling between source ticks does not add jitter", () => {
  for (const fps of [30, 75]) {
    const poses = new MotionBuffer<number>();
    let next = 0;
    for (let frame = 0; frame < fps * 5; frame++) {
      const now = frame / fps;
      while (next <= frame * 20 / fps) {
        poses.track(BigInt(next), next, now);
        next++;
      }
      const x = render(poses, now);
      if (frame > fps * 2) assert.ok(Math.abs(now * 20 - x - 1) < .01);
    }
  }
});

test("a delivery stall adds temporary headroom then returns to one tick", () => {
  const poses = new MotionBuffer<number>();
  let next = 0;
  let previous = 0;
  for (let frame = 0; frame <= 300; frame++) {
    const now = frame / 60;
    // Rendering continues during a 200 ms stall. Five poses arrive together.
    while ((frame < 30 || frame >= 42) && next <= frame / 3) {
      poses.track(BigInt(next), next, now);
      next++;
    }
    const x = render(poses, now);
    assert.ok(x >= previous && x <= next - 1);
    const delay = now * 20 - x;
    if (frame === 102) assert.ok(delay >= 1.5 && delay <= 2.5);
    if (frame === 300) assert.ok(Math.abs(delay - 1) < .01);
    previous = x;
  }
});

test("steady motion stays one source tick behind and modest jitter cannot reverse or stall playback", () => {
  for (const jitter of [0, .02]) {
    const poses = new MotionBuffer<number>();
    let next = 0;
    let previous = 0;
    for (let frame = 0; frame < 600; frame++) {
      const now = frame / 60;
      while (next / 20 + (next % 2) * jitter <= now) {
        poses.track(BigInt(next), next, now);
        next++;
      }
      const position = render(poses, now);
      assert.ok(position >= previous && position <= next - 1);
      if (frame > 120) {
        assert.ok(position - previous > .20 && position - previous < .46, String(position - previous));
        if (!jitter) assert.ok(Math.abs(now * 20 - position - 1) < .01);
      }
      previous = position;
    }
  }
});

test("explicit delay keeps its timing and invalid playback parameters fail early", () => {
  const poses = new MotionBuffer<number>(4);
  poses.track(0n, 0, 0);
  poses.track(4n, 4, .2);
  assert.ok(Math.abs(render(poses, .275) - 1.5) < .001);
  assert.throws(() => new MotionBuffer(0), RangeError);
  assert.throws(() => poses.track(0n, 0, Infinity), RangeError);
  assert.throws(() => poses.sampleAt(0, 0), RangeError);
  assert.throws(() => poses.sampleAt(NaN, .05), RangeError);
  assert.throws(() => poses.sampleAt(0, .05, 31), RangeError);
});
