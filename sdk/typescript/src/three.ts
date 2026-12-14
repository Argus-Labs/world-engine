import { MotionBuffer } from "./motion.js";
import type { Object3D } from "three";
import type { Sample, TableView } from "./mirror.js";

export type ViewOptions<T, V extends Object3D> = {
  /** Return one distinct object per entity. Shared geometry and materials are fine. */
  create: (entity: bigint, row: T) => V;
  /** Applied once on creation and whenever a new row is available. */
  update?: (view: V, row: T, entity: bigint) => void;
  /** Buffer sparse motion by this many server ticks (1–30). */
  delayTicks?: number;
  /** Called every render, after updates. */
  interpolate?: (view: V, sample: Sample<T>, entity: bigint) => void;
  /** The object has been detached. Recycle it or release its exclusively owned resources. */
  release?: (view: V, entity: bigint) => void;
};

/**
 * Attach the current table to a scene or group. Call render() before drawing
 * each frame, then dispose() on scene exit. No renderer or separate loop is created.
 */
export function bindTable<T, V extends Object3D>(
  table: TableView<T>,
  parent: Object3D,
  options: ViewOptions<T, V>,
) {
  const views = new Map<bigint, V>();
  const dirty = new Set<bigint>(table.keys());
  const delay = options.delayTicks;
  const motion = new Map<bigint, MotionBuffer<T>>();
  function record(id: bigint) {
    if (delay === undefined) return;
    const row = table.get(id);
    if (row === undefined) {
      motion.delete(id);
      return;
    }
    let buffer = motion.get(id);
    if (!buffer) {
      buffer = new MotionBuffer<T>(delay);
      motion.set(id, buffer);
    }
    buffer.push(table.tick, row);
  }
  if (delay !== undefined) {
    if (!Number.isInteger(delay) || delay < 1 || delay > 30)
      throw new RangeError("Choose a render delay of 1–30 ticks");
    for (const id of dirty) record(id);
  }
  let reset = false;
  let disposed = false;
  const unsubscribe = table.watch((keys, invalidated) => {
    reset ||= invalidated;
    if (invalidated || keys === null) {
      motion.clear();
      for (const id of views.keys()) dirty.add(id);
      keys = new Set(table.keys());
    }
    for (const id of keys) {
      dirty.add(id);
      record(id);
    }
  });

  function remove(id: bigint, view: V) {
    views.delete(id);
    view.removeFromParent();
    options.release?.(view, id);
  }

  function clear() {
    let failure: unknown;
    for (const [id, view] of views) {
      try {
        remove(id, view);
      } catch (error) {
        failure ??= error;
      }
    }
    if (failure) throw failure;
  }

  function dispose() {
    if (disposed) return;
    disposed = true;
    unsubscribe();
    motion.clear();
    dirty.clear();
    clear();
  }

  function render() {
    if (disposed) return;
    try {
      if (reset) {
        reset = false;
        clear();
        for (const id of table.keys()) dirty.add(id);
      }
      for (const id of dirty) {
        const row = table.get(id);
        let view = views.get(id);
        if (row === undefined) {
          if (view) remove(id, view);
          continue;
        }
        if (!view) {
          view = options.create(id, row);
          if (disposed) {
            remove(id, view);
            return;
          }
          views.set(id, view);
          parent.add(view);
        }
        options.update?.(view, row, id);
      }
      dirty.clear();
      if (options.interpolate) {
        for (const [id, view] of views) {
          const sample =
            delay === undefined ? table.sample(id) : motion.get(id)?.sample(table.tick, table.elapsedTicks);
          if (sample) options.interpolate(view, sample, id);
        }
      }
    } catch (error) {
      dispose();
      throw error;
    }
  }

  render();
  return {
    render,
    dispose,
    /** Snap a teleported object to its latest confirmed position. */
    snap(entity: bigint) {
      if (disposed) return;
      motion.delete(entity);
      record(entity);
    },
    get: (entity: bigint) => views.get(entity),
    get size() {
      return views.size;
    },
  };
}
