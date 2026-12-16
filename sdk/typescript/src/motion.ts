import type { Sample } from "./mirror.js";

/** A bounded source-tick timeline for one moving object. */
export class MotionBuffer<T> {
  private points: { tick: bigint; row: T }[] = [];
  private progress = 0;

  private interval = 1;
  constructor(readonly delayTicks?: number) {}

  push(tick: bigint, row: T) {
    const last = this.points.at(-1);
    if (last && tick < last.tick) this.clear();
    if (last && tick > last.tick) {
      const gap = tick - last.tick;
      this.interval = gap <= 30n ? Number(gap) : 1;
    }
    if (last && tick === last.tick) {
      last.row = row;
      return;
    }
    if (this.points.length === 32) {
      this.points.shift();
      this.progress = 0;
    }
    this.points.push({ tick, row });
  }

  clear() {
    this.points.length = 0;
    this.interval = 1;
    this.progress = 0;
  }

  sample(tick: bigint, elapsedTicks: number, jitterTicks = 0): Sample<T> | undefined {
    const delay = this.delayTicks ?? Math.min(30, this.interval + jitterTicks);
    while (this.points.length > 1) {
      const [a, b] = this.points;
      const span = Number(b.tick - a.tick);
      // Subtract before converting to preserve precision on long-running worlds.
      const offset = Number(tick - a.tick) + elapsedTicks - delay;
      if (offset < span) {
        // A late frame must never rewind the displayed position.
        this.progress = Math.max(this.progress, offset / span);
        return { previous: a.row, current: b.row, alpha: this.progress };
      }
      this.points.shift();
      this.progress = 0;
    }
    const last = this.points[0];
    if (last) return { previous: last.row, current: last.row, alpha: 1 };
  }
}
