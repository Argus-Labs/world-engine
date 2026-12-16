export type InputFrame<Input> = Readonly<{ sequence: number; input: Input }>;
type Snapshot<State> = { through: number; state: State };

export interface InputOptions<State, Input> {
  /** A pure fixed step, used for both prediction and replay. */
  simulate: (state: State, input: Input) => State;
  /** Send the whole pending prefix in sequence order. A reply does not retire any input. */
  send: (batch: readonly InputFrame<Input>[]) => Promise<void>;
  /** True while the transport cannot dispatch a second batch. Coalesce until the next poll. */
  uploading?: () => boolean;
  /** Speculative steps allowed by the server's catch-up budget. Defaults to 12. */
  window?: number;
  /** Reset an external physics solver to an authoritative pose before replay. */
  restore?: (state: State) => void;
}

function cursor(value: number): void {
  if (!Number.isInteger(value) || value < 0 || value > 0xffffffff)
    throw new RangeError("Expected a uint32 input sequence");
}

/** Fixed-step prediction for one locally controlled entity. Keep inputs and poses immutable. */
export class InputStream<State, Input> {
  private frames: InputFrame<Input>[] = [];
  private snapshots: Snapshot<State>[] = [];
  private uploads = new Set<number>();
  private issued = 0;
  private acknowledged = 0;
  private limit = 12;
  private quietTicks = 0;
  private unsent = false;
  private failure: unknown;
  private dropped = 0;
  private coalesced = 0;

  constructor(private readonly options: InputOptions<State, Input>) {
    this.window = options.window ?? 12;
  }

  get window() { return this.limit; }
  set window(value: number) {
    if (!Number.isInteger(value) || value < 1 || value > 128)
      throw new RangeError("Prediction window must be 1–128 steps");
    this.limit = value;
  }

  get pending(): readonly InputFrame<Input>[] { return this.frames; }
  get confirmed() { return this.acknowledged; }
  get droppedSnapshots() { return this.dropped; }
  get coalescedBatches() { return this.coalesced; }
  get lastSendError() { return this.failure; }

  /** Drain snapshots, then send at most one prefix including this render's input.
   * Pass zero ticks between steps, or undefined input while at rest. */
  advance(state: State, input: Input | undefined, ticks: number,
    corrected?: (before: State, after: State) => void): State {
    if (!Number.isSafeInteger(ticks) || ticks < 0) throw new RangeError("Expected a non-negative tick count");
    while (this.snapshots.length) {
      const snapshot = this.reconcile();
      if (snapshot) {
        corrected?.(state, snapshot.state);
        state = snapshot.state;
      }
    }
    if (ticks && input !== undefined) return this.step(state, input, ticks);
    if (ticks) this.idle(ticks);
    else if (this.unsent && this.frames.length) this.flush();
    return state;
  }

  /** Sample one input for the elapsed fixed ticks. Send one batch, even after a long frame. */
  step(state: State, input: Input, ticks = 1): State {
    if (!Number.isSafeInteger(ticks) || ticks < 1) throw new RangeError("Expected a positive tick count");
    const steps = Math.max(0, Math.min(ticks, this.limit - this.frames.length));
    if (this.issued + steps > 0xffffffff) throw new RangeError("Input sequence exhausted");
    for (let i = 0; i < steps; i++) {
      state = this.options.simulate(state, input);
      this.frames.push({ sequence: ++this.issued, input });
      if (this.unsent) this.coalesced++;
      this.unsent = true;
    }
    if (steps) this.flush();
    else this.idle(ticks);
    return state;
  }

  /** Retry pending input on fixed ticks that produce no new movement. */
  idle(ticks = 1) {
    if (!Number.isSafeInteger(ticks) || ticks < 1) throw new RangeError("Expected a positive tick count");
    if (!this.frames.length) return;
    this.quietTicks += Math.min(ticks, 4);
    if (this.unsent || this.quietTicks >= 4) this.flush();
  }

  private flush() {
    if (this.uploads.size >= 4 || this.uploads.has(this.issued)) return;
    // Leave one slot per avatar even on a busy shared connection. Once a
    // request is in flight, wait to encode its successor until it can leave.
    if (this.uploads.size && this.options.uploading?.()) return;
    this.quietTicks = 0;
    this.unsent = false;
    const uploads = this.uploads;
    const through = this.issued;
    let task: Promise<void>;
    try {
      task = this.options.send(this.frames.slice());
    } catch (error) {
      this.failure = error;
      return;
    }
    uploads.add(through);
    void task.then(
      () => uploads.delete(through),
      (error: unknown) => {
        uploads.delete(through);
        if (this.uploads === uploads) this.failure = error;
      },
    );
  }

  /** Retain only the first snapshot for each advancing input sequence. */
  queueSnapshot(through: number, state: State) {
    cursor(through);
    if (through <= (this.snapshots.at(-1)?.through ?? this.acknowledged)) return;
    if (this.snapshots.length === 32) {
      this.snapshots.shift();
      this.dropped++;
    }
    this.snapshots.push({ through, state });
  }

  /** Drain before taking any new steps for the render frame. */
  reconcile(): Snapshot<State> | undefined {
    const pose = this.snapshots.shift();
    if (!pose) {
      // A release can be the last coalesced step. Flush even if the game takes no more steps.
      if (this.unsent && this.frames.length) this.flush();
      return;
    }
    this.acknowledged = pose.through;
    this.issued = Math.max(this.issued, pose.through);
    while (this.frames.length && this.frames[0].sequence <= pose.through) this.frames.shift();
    if (!this.frames.length) this.unsent = false;
    this.options.restore?.(pose.state);
    for (const frame of this.frames) pose.state = this.options.simulate(pose.state, frame.input);
    return pose;
  }

  /** Recompute derived input data, for example after a speed correction. */
  updatePending(update: (input: Input) => Input) {
    this.frames = this.frames.map(({ sequence, input }) => ({ sequence, input: update(input) }));
  }

  clearSnapshots() {
    this.snapshots.length = 0;
  }

  /** New baseline for the same avatar. Never reuse a sequence, even if the server rolled back. */
  resume(through: number) {
    cursor(through);
    this.acknowledged = through;
    this.issued = Math.max(this.issued, through);
    this.frames.length = 0;
    this.clearSnapshots();
    this.quietTicks = 0;
    this.unsent = false;
    this.uploads = new Set();
    this.failure = undefined;
  }

  discard() { this.resume(this.issued); }
}
