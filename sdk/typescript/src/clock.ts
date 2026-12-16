/** Timing observed by one client. A presentation estimate, never authority. */
export class SessionClock {
  private tick = 0n;
  private floor = 0n;
  private rate = 0;
  private arrival = 0;
  private latency?: number;
  private jitter = 0;

  constructor(readonly now: () => number) {}

  get commandLatencyMs() { return this.latency ?? 0; }
  get jitterMs() { return this.jitter; }
  get jitterTicks() { return Math.min(8, Math.floor(this.jitter * this.rate / 500)); }
  get estimatedTick() { return this.estimate(this.now()); }

  private estimate(now: number) {
    const lead = Math.min(250, Math.max(0, now - this.arrival + this.commandLatencyMs / 2));
    const tick = this.tick + BigInt(Math.floor(lead * this.rate / 1000));
    return tick < this.floor ? this.floor : tick;
  }

  baseline(tick: bigint, rate: number) {
    this.tick = this.floor = tick;
    this.rate = rate;
    this.arrival = this.now();
    this.jitter = 0;
    this.latency = undefined;
  }

  frame(tick: bigint) {
    const now = this.now();
    this.floor = this.estimate(now);
    if (this.rate) {
      const error = Math.abs(now - this.arrival - Number(tick - this.tick) * (1000 / this.rate));
      this.jitter += (Math.min(error, 8000 / this.rate) - this.jitter) / 8;
    }
    this.arrival = now;
    this.tick = tick;
  }

  reply(sent: number) {
    const latency = Math.max(0, this.now() - sent);
    this.latency = this.latency === undefined ? latency : this.latency + (latency - this.latency) / 8;
  }
}

export type NetworkClock = Pick<SessionClock, "commandLatencyMs" | "jitterMs" | "jitterTicks" | "estimatedTick">;
