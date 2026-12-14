import { create, fromBinary, type Message } from "@bufbuild/protobuf";
import { messageDesc, type GenFile } from "@bufbuild/protobuf/codegenv2";
import type {
  Baseline,
  Reply,
  SingletonUpsert,
  TableDeletes,
  TableUpserts,
  TickFrame,
} from "@argus-labs/proto/worldengine/world/v2/frame_pb.js";

class Rows<T> extends Map<bigint, T> {
  first(): T | undefined {
    return this.values().next().value;
  }
}

export type TableView<T> = ReadonlyMap<bigint, T> & Pick<Rows<T>, "first">;

// Keep the map object stable when a new baseline replaces its contents.
type Table = {
  put(key: bigint, bytes: Uint8Array): void;
  remove(key: bigint): void;
  clear(): void;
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

  constructor(readonly file: GenFile) {}

  table<T extends Message>(id: number, index: number): TableView<T> {
    const schema = messageDesc<T>(this.file, index);
    const rows = new Rows<T>();
    this.tables.set(id, {
      put: (key, bytes) => rows.set(key, fromBinary(schema, bytes)),
      remove: (key) => rows.delete(key),
      clear: () => rows.clear(),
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
    for (const table of this.tables.values()) table.clear();
    for (const set of this.values.values()) set(new Uint8Array());
    for (const p of this.parts) this.upsert(p.tables, p.singletons);
    this.parts = [];
    this.tick = part.tick;
  }

  frame(frame: TickFrame, reply: (value: Reply) => void) {
    if (this.parts.length || this.tick === undefined || frame.tick <= this.tick)
      throw new Error("Out-of-order world frame");
    this.tick = frame.tick;
    this.upsert(frame.upserts, frame.singletons);
    for (const batch of frame.events) {
      const dispatch = this.events.get(batch.typeId);
      if (dispatch) for (const bytes of batch.payloads) dispatch(bytes);
    }
    for (const batch of frame.deletes) applyRows(batch, this.tables.get(batch.typeId));
    for (const result of frame.replies) reply(result);
  }
}
