/** Replay only pure movement over the latest confirmed state. The generated
 * command's promise is the acknowledgement, including rejection and disconnect. */
export class Prediction<State, Input> {
  private pending = new Set<{ tick: bigint; input: Input }>();

  constructor(
    private readonly send: (input: Input) => Promise<void>,
    private readonly step: (state: State, input: Input, tick: bigint) => State,
  ) {}

  async submit(tick: bigint, input: Input): Promise<void> {
    if (this.pending.size >= 128) throw new Error("Prediction window full");
    const entry = { tick, input };
    this.pending.add(entry);
    try {
      await this.send(input);
    } finally {
      this.pending.delete(entry);
    }
  }

  sample(confirmed: State): State {
    for (const { tick, input } of this.pending) confirmed = this.step(confirmed, input, tick);
    return confirmed;
  }

  /** Drop speculation when the local actor or baseline changes. Does not cancel commands. */
  reset() {
    this.pending.clear();
  }
}
