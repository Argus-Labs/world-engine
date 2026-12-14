import { create, fromBinary, type Message } from "@bufbuild/protobuf";
import { messageDesc, type GenFile } from "@bufbuild/protobuf/codegenv2";
import type {
  Baseline,
  Reply,
  SingletonUpsert,
  TableDeletes,
  TableUpserts,
  TickFrame,
} from "./proto/worldengine/world/v2/frame_pb.js";

export type Sample<T> = { previous: T; current: T; alpha: number };

// A null set means the entire table was replaced. The set is borrowed for
// the duration of the callback. A reset invalidates even matching IDs.
type Watcher = (changed: ReadonlySet<bigint> | null, reset: boolean) => void;

class Rows<T> extends Map<bigint, T> {
  private watchers = new Set<Watcher>();
  private changed = new Set<bigint>();
  private previous?: Map<bigint, T>;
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
    const previous = this.previous.get(key);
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
    this.previous?.clear();
    if (reset) {
      this.clear();
      this.replaced = true;
    }
  }

  put(key: bigint, value: T) {
    const old = this.get(key);
    if (this.previous && old !== undefined && !this.previous.has(key)) this.previous.set(key, old);
    this.set(key, value);
    if (!this.replaced && this.watchers.size) this.changed.add(key);
  }

  remove(key: bigint) {
    if (this.delete(key) && !this.replaced && this.watchers.size) this.changed.add(key);
    this.previous?.delete(key);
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
  Pick<Rows<T>, "first" | "only" | "sample" | "watch" | "tick" | "elapsedTicks">;

// Keep the map object stable when a new baseline replaces its contents.
type Table = {
  put(key: bigint, bytes: Uint8Array): void;
  remove(key: bigint): void;
  begin(reset: boolean): void;
  publish(reset: boolean): void;
};

function applyRows(batch: TableUpserts | TableDeletes, table?: Table) {
  const { indexes, generations } = batch;
  if (indexes.length !== generations.length || ("rows" in batch && indexes.length !== batch.rows.length))
    throw new Error("Mismatched entity columns");
  if (!table) return;
  for (let i = 0; i < indexes.length; i++) {
    const key = (BigInt(indexes[i]) << 32n) | BigInt(generations[i]);
    if ("rows" in batch) {
      if (!generations[i]) throw new Error("Invalid entity generation");
      table.put(key, batch.rows[i]);
    } else table.remove(key);
  }
}

export class Mirror {
  private tables = new Map<number, Table>();
  private values = new Map<number, (bytes: Uint8Array) => void>();
  private events = new Map<number, (bytes: Uint8Array) => void>();
  private parts: Baseline[] = [];
  tick?: bigint;

  tickRate = 0;
  private frameTime = 0;
  constructor(
    readonly file: GenFile,
    private now = () => performance.now(),
  ) {}

  elapsedTicks() {
    return Math.max(0, ((this.now() - this.frameTime) * this.tickRate) / 1000);
  }

  alpha() {
    return this.tickRate > 0 ? Math.min(1, this.elapsedTicks()) : 1;
  }

  // A fresh stream must complete its own baseline before it can apply deltas.
  beginStream(changedEpoch: boolean) {
    this.parts = [];
    this.tick = undefined;
    if (changedEpoch) {
      this.clear();
      this.publish(true);
    }
  }

  private clear() {
    for (const table of this.tables.values()) table.begin(true);
    for (const set of this.values.values()) set(new Uint8Array());
  }

  private publish(reset = false) {
    for (const table of this.tables.values()) table.publish(reset);
  }

  table<T extends Message>(id: number, index: number): TableView<T> {
    const schema = messageDesc<T>(this.file, index);
    const rows = new Rows<T>(this);
    this.tables.set(id, {
      put: (key, bytes) => rows.put(key, fromBinary(schema, bytes)),
      remove: (key) => rows.remove(key),
      begin: (reset) => rows.begin(reset),
      publish: (reset) => rows.publish(reset),
    });
    return rows;
  }

  singleton<T extends Message>(id: number, index: number) {
    const schema = messageDesc<T>(this.file, index);
    let value = create(schema);
    this.values.set(id, (bytes) => {
      value = fromBinary(schema, bytes);
    });
    return () => value;
  }

  event<T extends Message>(id: number, index: number) {
    const schema = messageDesc<T>(this.file, index);
    const handlers = new Set<(value: T) => void>();
    this.events.set(id, (bytes) => {
      const value = fromBinary(schema, bytes);
      for (const handler of handlers) handler(value);
    });
    return (handler: (value: T) => void) => {
      handlers.add(handler);
      return () => handlers.delete(handler);
    };
  }

  private upsert(rows: TableUpserts[], values: SingletonUpsert[]) {
    for (const batch of rows) applyRows(batch, this.tables.get(batch.typeId));
    for (const entry of values) this.values.get(entry.typeId)?.(entry.value);
  }

  baseline(part: Baseline) {
    if (this.parts.length && this.parts[0].tick !== part.tick)
      throw new Error("Baseline tick changed between parts");
    this.parts.push(part);
    if (part.more) return;
    this.clear();
    for (const p of this.parts) this.upsert(p.tables, p.singletons);
    this.parts = [];
    this.frameTime = this.now();
    this.tick = part.tick;
    this.publish();
  }

  frame(frame: TickFrame, reply: (value: Reply) => void) {
    if (this.parts.length || this.tick === undefined || frame.tick <= this.tick)
      throw new Error("Out-of-order world frame");
    this.frameTime = this.now();
    for (const table of this.tables.values()) table.begin(false);
    this.tick = frame.tick;
    this.upsert(frame.upserts, frame.singletons);
    for (const batch of frame.events) {
      const dispatch = this.events.get(batch.typeId);
      if (dispatch) for (const bytes of batch.payloads) dispatch(bytes);
    }
    for (const batch of frame.deletes) applyRows(batch, this.tables.get(batch.typeId));
    for (const result of frame.replies) reply(result);
    this.publish(frame.reset);
  }
}
