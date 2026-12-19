import { MotionBuffer, type Sample } from "./motion.js";
import { Vector3, type Object3D } from "three";
import type { SyncKey, SyncMapView } from "./session.js";

export type ViewOptions<T, V extends Object3D, K extends SyncKey = bigint> = {
  /** Return one distinct object per entity. Shared geometry and materials are fine. */
  create: (entity: K, row: T) => V;
  /** Applied once on creation and whenever a new row is available. */
  update?: (view: V, row: T, entity: K) => void;
  /** An owner-only map whose keys identify locally controlled entities. */
  owner?: Pick<SyncMapView<K, unknown>, "has" | "watch">;
  /** Called on initial binding and control changes. Locally controlled objects skip interpolation. */
  ownership?: (view: V, local: boolean, entity: K) => void;
  /** Render a predicted owner using its newest confirmed row instead of an interpolated pose. */
  renderOwner?: (view: V, row: T, entity: K) => void;
  /** Fixed delay in ticks (1–30). By default, follow the source interval and measured jitter. */
  delayTicks?: number;
  /** Called every render, after updates. */
  interpolate?: (view: V, sample: Sample<T>, entity: K) => void;
  /** The object has been detached. Recycle it or release its exclusively owned resources. */
  release?: (view: V, entity: K) => void;
};

/**
 * Attach a replicated {@link SyncMapView} to a Three.js scene or group. Call `render()` before
 * drawing each frame, then `dispose()` on scene exit. No renderer or separate loop is created.
 */
export function bindTable<T, V extends Object3D, K extends SyncKey = bigint>(
  table: SyncMapView<K, T>,
  parent: Object3D,
  options: ViewOptions<T, V, K>,
) {
  const views = new Map<K, V>();
  const dirty = new Set<K>(table.keys());
  const local = new Set<K>();
  const delay = options.delayTicks;
  const motion = new Map<K, MotionBuffer<T>>();
  function record(id: K) {
    if (!options.interpolate) return;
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
    buffer.track(table.tick, row, table.receivedAt);
  }
  if (delay !== undefined) {
    if (!Number.isInteger(delay) || delay < 1 || delay > 30)
      throw new RangeError("Choose a render delay of 1–30 ticks");
  }
  for (const id of dirty) record(id);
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

  const unwatchOwner = options.owner?.watch((keys) => {
    for (const id of keys ?? table.keys()) dirty.add(id);
  });

  function remove(id: K, view: V) {
    local.delete(id);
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
    unwatchOwner?.();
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
        const created = !view;
        if (!view) {
          view = options.create(id, row);
          if (disposed) {
            remove(id, view);
            return;
          }
          views.set(id, view);
          parent.add(view);
        }
        const owned = options.owner?.has(id) ?? false;
        if (created || owned !== local.has(id)) {
          if (owned) local.add(id);
          else local.delete(id);
          if (!created) {
            motion.delete(id);
            record(id);
          }
          options.ownership?.(view, owned, id);
          if (disposed) return;
        }
        options.update?.(view, row, id);
      }
      dirty.clear();
      if (options.interpolate || options.renderOwner) {
        const elapsed = table.elapsedTicks;
        const step = table.tickRate > 0 ? 1 / table.tickRate : 0;
        const now = table.receivedAt + elapsed * step;
        for (const [id, view] of views) {
          if (local.has(id)) {
            const row = table.get(id);
            if (row !== undefined) options.renderOwner?.(view, row, id);
            continue;
          }
          const buffer = motion.get(id);
          const sample =
            step && delay === undefined
              ? buffer?.sampleAt(now, step)
              : buffer?.sample(table.tick, elapsed, table.jitterTicks);
          if (sample) options.interpolate?.(view, sample, id);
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
    snap(entity: K) {
      if (disposed) return;
      motion.delete(entity);
      record(entity);
    },
    get: (entity: K) => views.get(entity),
    isOwner: (entity: K) => local.has(entity),
    get size() {
      return views.size;
    },
  };
}

/** Position error belongs to the renderer. The simulation uses its reconciled pose immediately. */
export class PositionCorrection {
  private readonly offset = new Vector3();

  preserve(before: Vector3, corrected: Vector3, maxDistance = Infinity) {
    this.offset.subVectors(before, corrected).clampLength(0, Math.max(0, maxDistance));
  }

  /** Set position from the simulation before calling this once per render. */
  apply(position: Vector3, deltaSeconds: number, halfLife = 0.06) {
    this.offset.multiplyScalar(halfLife > 0 ? 0.5 ** (Math.max(0, deltaSeconds) / halfLife) : 0);
    return position.add(this.offset);
  }

  clear() {
    this.offset.setScalar(0);
  }
}
