import { InputStream } from "./input.js";
import type { TableView } from "./mirror.js";

export interface ControlOptions<State extends object, Marker, Input> {
  /** Public pose and the single owner-only marker on that same entity. */
  state: TableView<State>;
  owner: TableView<Marker>;
  through: (marker: Marker) => number;
  /** A changed key replaces the pose, for example at the start of another round. */
  resetKey?: () => number | bigint | string;
  simulate: (state: State, input: Input) => State;
  send: (first: number, steps: Input[]) => Promise<void>;
  window?: number;
  corrected?: (before: State, after: State) => void;
  reset?: () => void;
}

type Link = {
  readonly tickRate: number;
  readonly online: boolean;
  readonly uploading: boolean;
  readonly baselineId: number;
  readonly worldId: number;
};

/** Drive one avatar from the latest complete frame, independently of the render frequency. */
export function control<State extends object, Marker, Input>(
  link: Link, options: ControlOptions<State, Marker, Input>,
) {
  const createStream = () => new InputStream<State, Input>({
    simulate: options.simulate,
    uploading: () => link.uploading,
    send: batch => options.send(batch[0].sequence, batch.map(f => f.input)),
    window: options.window,
  });
  let inputs = createStream();
  let current: State | undefined;
  let actor: bigint | undefined;
  let baseline = -1;
  let world = -1;
  let key: ReturnType<NonNullable<typeof options.resetKey>> | undefined;
  let fraction = 0;

  function advance(seconds: number, input?: Input): State | undefined {
    if (!Number.isFinite(seconds) || seconds < 0) throw new RangeError("Expected a non-negative render delta");
    if (!link.online) return current;
    const next = options.owner.keys().next().value;
    const marker = options.owner.only();
    const pose = next === undefined ? undefined : options.state.get(next);
    if (!pose || marker === undefined) {
      if (actor !== undefined) {
        inputs.discard();
        options.reset?.();
      }
      actor = undefined;
      current = undefined;
      return;
    }

    const nextKey = options.resetKey?.();
    const through = options.through(marker);
    if (!current || next !== actor || world !== link.worldId || baseline !== link.baselineId || key !== nextKey) {
      if (world !== link.worldId || actor !== next) inputs = createStream();
      inputs.resume(through);
      actor = next;
      baseline = link.baselineId;
      world = link.worldId;
      key = nextKey;
      fraction = 0;
      current = pose;
      options.reset?.();
    } else {
      inputs.queueSnapshot(through, pose);
      const correction = inputs.reconcile();
      if (correction) {
        options.corrected?.(current, correction.state);
        current = correction.state;
      } else if (inputs.pending.length === 0 && through === inputs.confirmed && current !== pose) {
        current = pose;
      }
    }

    // A background tab may resume seconds later. Never burst beyond the server window.
    fraction += seconds * link.tickRate;
    const due = Math.floor(fraction);
    fraction -= due;
    if (due > 0) {
      if (input === undefined) inputs.idle(Math.min(due, inputs.window));
      else current = inputs.step(current, input, Math.min(due, inputs.window));
    }
    return current;
  }

  return {
    advance,
    get entity() { return actor; },
    get state() { return current; },
    get pending() { return inputs.pending.length; },
    get confirmed() { return inputs.confirmed; },
    get lastSendError() { return inputs.lastSendError; },
  };
}
