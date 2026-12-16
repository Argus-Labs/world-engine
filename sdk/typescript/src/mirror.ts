import { create, fromBinary, type Message } from "@bufbuild/protobuf";
import { messageDesc, type GenFile, type GenMessage } from "@bufbuild/protobuf/codegenv2";
import type {
  Baseline,
  Reply,
  SingletonUpsert,
  TableDeletes,
  TableUpserts,
  TickFrame,
} from "./proto/worldengine/world/v2/frame_pb.js";
import { SessionClock, type NetworkClock } from "./clock.js";
import { payloadChecks, payloadDepth, type Limits } from "./payload.js";

export type Sample<T> = { previous: T; current: T; alpha: number };

// A null set means the entire table was replaced. The set is borrowed for
// the duration of the callback. A reset invalidates even matching IDs.
type Watcher = (changed: ReadonlySet<bigint> | null, reset: boolean) => void;

type HistoryEntry<T> = { value?: T };

class Rows<T> extends Map<bigint, T> {
  private watchers = new Set<Watcher>();
  private changed = new Set<bigint>();
  private previous?: Map<bigint, HistoryEntry<T>>;
  private recorded: HistoryEntry<T>[] = [];
  private replaced = false;
  constructor(private clock: Mirror) {
    super();
  }

  get tick() {
    return this.clock.tick ?? 0n;
  }
  get elapsedTicks() {
    return this.clock.elapsedTicks();
  }

  get jitterTicks() { return this.clock.networkClock.jitterTicks; }
  get tickRate() { return this.clock.tickRate; }
  /** Local monotonic seconds when the latest complete frame arrived. */
  get receivedAt() { return this.clock.receivedAt; }

  first(): T | undefined {
    return this.values().next().value;
  }

  private singleKey() {
    if (this.size > 1) throw new Error("Expected at most one row. Select an entity ID instead.");
    return this.keys().next().value;
  }

  only(): T | undefined {
    const key = this.singleKey();
    return key === undefined ? undefined : this.get(key);
  }

  // Allocate history only for tables the renderer samples.
  sample(key = this.singleKey()): Sample<T> | undefined {
    this.previous ??= new Map();
    if (key === undefined) return;
    const current = this.get(key);
    if (current === undefined) return;
    const previous = this.previous.get(key)?.value;
    return {
      previous: previous ?? current,
      current,
      alpha: previous === undefined ? 1 : this.clock.alpha(),
    };
  }

  watch(handler: Watcher) {
    this.watchers.add(handler);
    return () => this.watchers.delete(handler);
  }

  begin(reset: boolean) {
    // Keep the lookup slots for moving entities. Drop just the previous
    // tick's values, even when this frame doesn't touch the table.
    for (const entry of this.recorded) entry.value = undefined;
    this.recorded.length = 0;
    if (reset) {
      this.previous?.clear();
      this.clear();
      this.replaced = true;
    }
  }

  // Multiple upserts for the same entity share the pre-frame value.
  private remember(key: bigint) {
    if (!this.previous) return;
    const old = this.get(key);
    if (old === undefined) return;
    let entry = this.previous.get(key);
    if (!entry) {
      entry = {};
      this.previous.set(key, entry);
    }
    if (entry.value !== undefined) return;
    entry.value = old;
    this.recorded.push(entry);
  }

  put(key: bigint, value: T) {
    this.remember(key);
    this.set(key, value);
    if (!this.replaced && this.watchers.size) this.changed.add(key);
  }

  remove(key: bigint) {
    if (this.delete(key) && !this.replaced && this.watchers.size) this.changed.add(key);
    const entry = this.previous?.get(key);
    if (entry) {
      entry.value = undefined;
      this.previous?.delete(key);
    }
  }

  publish(reset: boolean) {
    if (!this.replaced && !this.changed.size && !reset) return;
    try {
      for (const watcher of this.watchers) watcher(this.replaced ? null : this.changed, reset);
    } finally {
      this.changed.clear();
      this.replaced = false;
    }
  }
}

export type TableView<T> = ReadonlyMap<bigint, T> &
  Pick<Rows<T>, "first" | "only" | "sample" | "watch" | "tick" | "elapsedTicks" | "jitterTicks" | "tickRate" | "receivedAt">;

// Decode a whole message before changing the visible state. One deferred
// write per batch keeps memory proportional to the delta, not the world.
type Apply = () => void;
type Table = {
  stage(batch: TableUpserts): Apply;
  remove(key: bigint): void;
  begin(reset: boolean): void;
  publish(reset: boolean): void;
};
type Singleton = {
  stage(bytes: Uint8Array): Apply;
  clear(): void;
};

function checkColumns({ indexes, generations }: TableUpserts | TableDeletes, count = indexes.length) {
  if (indexes.length !== generations.length || indexes.length !== count)
    throw new Error("Mismatched entity columns");
}

function entity(batch: TableUpserts | TableDeletes, index: number) {
  return (BigInt(batch.indexes[index]) << 32n) | BigInt(batch.generations[index]);
}

export class Mirror {
  private tables = new Map<number, Table>();
  private values = new Map<number, Singleton>();
  private events = new Map<number, (payloads: Uint8Array[]) => Apply>();
  private eventBytes?: number;
  private orderedEvents: { order: number; deliver: () => void }[] = [];
  private baselineTick?: bigint;
  private baselineWrites: Apply[] = [];
  private waitingForBaseline = true;
  tick?: bigint;

  tickRate = 0;
  baselineId = 0;
  worldId = 0;
  protected readonly timing: SessionClock;
  get networkClock(): NetworkClock { return this.timing; }
  private frameTime = 0;
  get receivedAt() { return this.frameTime / 1000; }
  protected readonly checks: ReturnType<typeof payloadChecks>;
  constructor(
    readonly file: GenFile,
    private now = () => performance.now(),
    limits?: Limits,
  ) {
    this.checks = payloadChecks(limits);
    this.timing = new SessionClock(now);
  }

  private decoder<T extends Message>(schema: GenMessage<T>) {
    const check = this.checks(schema);
    return (data: Uint8Array) => {
      check(data);
      return fromBinary(schema, data, { recursionLimit: payloadDepth });
    };
  }

  elapsedTicks() {
    return Math.max(0, ((this.now() - this.frameTime) * this.tickRate) / 1000);
  }

  alpha() {
    return this.tickRate > 0 ? Math.min(1, this.elapsedTicks()) : 1;
  }

  // A fresh stream must complete its own baseline before it can apply deltas.
  beginStream(changedEpoch: boolean) {
    this.baselineTick = undefined;
    this.baselineWrites.length = 0;
    this.waitingForBaseline = true;
    if (changedEpoch) {
      this.worldId++;
      this.tick = undefined;
      this.clear();
      this.publish(true);
    }
  }

  private clear() {
    for (const table of this.tables.values()) table.begin(true);
    for (const singleton of this.values.values()) singleton.clear();
  }

  private publish(reset = false) {
    for (const table of this.tables.values()) table.publish(reset);
  }

  table<T extends Message>(id: number, index: number): TableView<T> {
    const decode = this.decoder(messageDesc<T>(this.file, index));
    const rows = new Rows<T>(this);
    this.tables.set(id, {
      stage: (batch) => {
        const decoded = batch.rows.map((bytes, i) => {
          if (!batch.generations[i]) throw new Error("Invalid entity generation");
          return decode(bytes);
        });
        return () => {
          for (let i = 0; i < decoded.length; i++) rows.put(entity(batch, i), decoded[i]);
        };
      },
      remove: (key) => rows.remove(key),
      begin: (reset) => rows.begin(reset),
      publish: (reset) => rows.publish(reset),
    });
    return rows;
  }

  singleton<T extends Message>(id: number, index: number) {
    const schema = messageDesc<T>(this.file, index);
    const decode = this.decoder(schema);
    let value = create(schema);
    this.values.set(id, {
      stage: (bytes) => {
        const decoded = decode(bytes);
        return () => {
          value = decoded;
        };
      },
      clear: () => {
        value = create(schema);
      },
    });
    return () => value;
  }

  /** Project several event types into a single feed, flushed in game-defined order per complete tick. */
  ordered<T>(receive: (value: T, bytes: number) => void) {
    let active = true;
    return {
      enqueue: (order: number, value: T) => {
        if (!active) return;
        const bytes = this.eventBytes;
        if (bytes === undefined) throw new Error("Enqueue during event delivery");
        if (!Number.isSafeInteger(order) || order < 0) throw new RangeError("Invalid event order");
        this.orderedEvents.push({ order, deliver: () => { if (active) receive(value, bytes); } });
      },
      dispose: () => { active = false; },
    };
  }

  event<T extends Message>(id: number, index: number) {
    const decode = this.decoder(messageDesc<T>(this.file, index));
    const handlers = new Set<(value: T) => void>();
    this.events.set(id, (payloads) => {
      const events = payloads.map(decode);
      return () => {
        for (let i = 0; i < events.length; i++) {
          this.eventBytes = payloads[i].length;
          try {
            for (const handler of handlers) handler(events[i]);
          } finally {
            this.eventBytes = undefined;
          }
        }
      };
    });
    return (handler: (value: T) => void) => {
      handlers.add(handler);
      return () => handlers.delete(handler);
    };
  }

  private stage(rows: TableUpserts[], values: SingletonUpsert[]) {
    const writes: Apply[] = [];
    for (const batch of rows) {
      checkColumns(batch, batch.rows.length);
      const table = this.tables.get(batch.typeId);
      if (table) writes.push(table.stage(batch));
    }
    for (const entry of values) {
      const singleton = this.values.get(entry.typeId);
      if (singleton) writes.push(singleton.stage(entry.value));
    }
    return writes;
  }

  baseline(part: Baseline) {
    if (this.baselineTick !== undefined && this.baselineTick !== part.tick)
      throw new Error("Baseline tick changed between parts");
    const writes = this.stage(part.tables, part.singletons);
    for (const apply of writes) this.baselineWrites.push(apply);
    if (part.more) {
      this.baselineTick = part.tick;
      return;
    }

    this.clear();
    for (const apply of this.baselineWrites) apply();
    this.baselineWrites.length = 0;
    this.baselineTick = undefined;
    this.waitingForBaseline = false;
    this.baselineId++;
    this.frameTime = this.now();
    this.tick = part.tick;
    this.timing.baseline(part.tick, this.tickRate);
    this.publish();
  }

  frame(frame: TickFrame, reply: (value: Reply) => void) {
    if (
      this.waitingForBaseline ||
      this.baselineTick !== undefined ||
      this.tick === undefined ||
      frame.tick <= this.tick
    )
      throw new Error("Out-of-order world frame");

    const writes = this.stage(frame.upserts, frame.singletons);
    for (const batch of frame.events) {
      const stage = this.events.get(batch.typeId);
      if (stage) writes.push(stage(batch.payloads));
    }
    for (const batch of frame.deletes) checkColumns(batch);

    this.frameTime = this.now();
    for (const table of this.tables.values()) table.begin(false);
    this.tick = frame.tick;
    if (frame.reset) {
      this.worldId++;
      this.timing.baseline(frame.tick, this.tickRate);
    } else this.timing.frame(frame.tick);
    try {
      // Event handlers see the upserts. Replies observe the deletions too.
      for (const apply of writes) apply();
      for (const batch of frame.deletes) {
        const table = this.tables.get(batch.typeId);
        if (table) for (let i = 0; i < batch.indexes.length; i++) table.remove(entity(batch, i));
      }
      for (const result of frame.replies) reply(result);
      this.publish(frame.reset);
      if (!frame.reset && this.orderedEvents.length) {
        this.orderedEvents.sort((a, b) => a.order - b.order);
        for (const item of this.orderedEvents) item.deliver();
      }
    } finally {
      this.orderedEvents.length = 0;
    }
  }
}
