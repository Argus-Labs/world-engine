/** Interpolated pair of consecutive state snapshots with blend factor `alpha` in `[0, 1]`. */
export type Sample<T> = { previous: T; current: T; alpha: number };

/** A bounded source-tick timeline for one moving object. Times are monotonic seconds. */
export class MotionBuffer<T> {
  private points: { tick: bigint; row: T; span: number }[] = [];
  private progress = 0;
  private interval = 0;
  private lastGap = 0;
  private arrival = 0;
  private renderedAt?: number;
  private renderedArrival = 0;
  private advanced = 0;
  private resumed = false;
  private jitter = 0;
  private burstDelay = 0;
  private lag = 0;

  constructor(readonly delayTicks?: number) {
    if (delayTicks !== undefined && (!Number.isInteger(delayTicks) || delayTicks < 1 || delayTicks > 30))
      throw new RangeError("Choose a render delay of 1–30 ticks");
  }

  /** Record a pose from an event or snapshot. A late arrival cannot rewind time. */
  track(tick: bigint, row: T, now: number) {
    if (!Number.isFinite(now)) throw new RangeError("Expected a finite arrival time");
    const last = this.points.at(-1);
    if (last && tick < last.tick) return;
    if (!last || tick !== last.tick) this.arrival = last ? Math.max(now, this.arrival) : now;
    this.push(tick, row);
  }

  /** For callers already driving a source clock. A lower tick starts a new timeline. */
  push(tick: bigint, row: T) {
    const last = this.points.at(-1);
    let span = 1;
    if (last && tick === last.tick) {
      last.row = row;
      return;
    }
    if (last && tick < last.tick) this.clear();
    else if (last) {
      const gap = Number(tick - last.tick);
      // Delta replication omits stationary rows. Don't turn an isolated
      // silence into the new send rate, or spread one step over the pause.
      if (gap <= 30 && (gap <= (this.interval || 4) || gap === this.lastGap)) this.interval = gap;
      this.lastGap = gap;
      span = this.delayTicks === undefined ? Math.min(gap, this.interval || 1) : gap;
      this.resumed ||= gap !== span;
      this.advanced = Math.min(32, this.advanced + span);
    }
    if (this.points.length === 32) this.advance();
    this.points.push({ tick, row, span });
  }

  private advance() {
    this.points.shift();
    this.progress = 0;
  }

  clear() {
    this.points.length = 0;
    this.interval = this.lastGap = this.progress = 0;
    this.renderedAt = undefined;
    this.resumed = false;
    this.advanced = this.lag = this.jitter = this.burstDelay = 0;
  }

  /** Pair with track. Render at the measured source cadence without extrapolating past the newest row. */
  sampleAt(now: number, stepSeconds: number, maxDelayTicks = 30): Sample<T> | undefined {
    if (!Number.isFinite(now) || !Number.isFinite(stepSeconds) || stepSeconds <= 0)
      throw new RangeError("Expected a finite time and positive tick duration");
    if (!Number.isInteger(maxDelayTicks) || maxDelayTicks < 1 || maxDelayTicks > 30)
      throw new RangeError("Choose a maximum delay of 1–30 ticks");
    const latest = this.points.at(-1);
    if (!latest) return;
    if (this.delayTicks !== undefined) return this.sample(latest.tick, Math.max(0, (now - this.arrival) / stepSeconds));
    const dt = this.renderedAt === undefined ? 0 : Math.max(0, (now - this.renderedAt) / stepSeconds);
    const cadence = this.interval || 1;
    const rebase = dt > 2;
    this.observeTiming(now, stepSeconds, cadence, dt, rebase);
    const age = Math.max(0, (now - this.arrival) / stepSeconds);

    // Advance at the source rate. Ease toward the target by varying playback
    // speed, instead of jumping a whole tick when measured jitter changes.
    const limit = Math.min(maxDelayTicks, cadence + 3);
    const extra = rebase ? Math.floor(2 * this.jitter) : 1.5 * this.jitter;
    const target = Math.min(limit, cadence + Math.max(extra, this.burstDelay)) - age;
    const predicted = this.lag + this.advanced - dt;
    const adjustment = Math.max(-dt * .25, Math.min(dt * .25, (target - predicted) * .25));
    const lag = this.renderedAt === undefined || rebase ? target : predicted + adjustment;
    this.resumed = false;
    this.lag = this.points.length === 1 ? 0 : Math.max(0, Math.min(limit, lag));
    this.advanced = 0;
    this.renderedAt = now;
    this.renderedArrival = this.arrival;
    return this.read(latest.tick, -this.lag);
  }

  private observeTiming(now: number, stepSeconds: number, cadence: number, dt: number, rebase: boolean) {
    if (this.renderedAt === undefined) {
      this.jitter = Math.max(0, Math.min(3, this.advanced - cadence)) / 1.5;
      return;
    }

    // A burst can arrive exactly on schedule in aggregate, hiding a stall.
    // Keep half the backlog (at most 1.5 ticks) and shed half a tick per second.
    if (this.resumed || rebase) this.burstDelay = 0;
    else {
      this.burstDelay = Math.max(0, this.burstDelay - dt * stepSeconds * .5);
      if (this.advanced >= cadence + 2 && dt < cadence)
        this.burstDelay = Math.max(this.burstDelay, Math.min(1.5, (this.advanced - cadence) * .5));
    }

    if (!this.advanced || this.resumed || this.arrival <= this.renderedArrival) return;
    // Frame polling rounds arrivals up to the render time. Use the expected
    // instant only when it falls strictly between polls. Retain precise timestamps.
    const due = this.renderedArrival + this.advanced * stepSeconds;
    if (this.arrival === now && this.advanced === cadence && dt < cadence &&
        due > this.renderedAt + stepSeconds * 1e-5 && due < now)
      this.arrival = due;
    const error = Math.abs((this.arrival - this.renderedArrival) / stepSeconds - this.advanced);
    this.jitter += (Math.min(8, error) - this.jitter) / 8;
  }

  sample(tick: bigint, elapsedTicks: number, jitterTicks = 0): Sample<T> | undefined {
    const delay = this.delayTicks ?? Math.min(30, (this.interval || 1) + Math.min(8, Math.max(0, jitterTicks)));
    return this.read(tick, elapsedTicks - delay);
  }

  private read(tick: bigint, offset: number): Sample<T> | undefined {
    while (this.points.length > 1) {
      const [a, b] = this.points;
      // Subtract before converting to preserve precision on long-running worlds.
      const remaining = Number(b.tick - tick) - offset;
      if (remaining > 0) {
        this.progress = Math.max(this.progress, 1 - remaining / b.span);
        return { previous: a.row, current: b.row, alpha: this.progress };
      }
      this.advance();
    }
    const last = this.points[0];
    if (last) return { previous: last.row, current: last.row, alpha: 1 };
  }
}
