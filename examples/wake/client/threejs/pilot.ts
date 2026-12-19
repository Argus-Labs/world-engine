import type { SyncMapView, TableWatchHandler } from "@argus-labs/world";
import type {
  connect,
  GameCourse,
  GameHelm,
  GameLagoon,
  GameSkiff,
  Steering,
} from "./generated/game.gen.ts";

export type Game = ReturnType<typeof connect>;
export type Skiff = GameSkiff;
export type Lagoon = GameLagoon;
export type Course = GameCourse;
export type { Steering };

export function steer(x: number, z: number, boost = false): Steering {
  const scale = 100 / Math.max(1, Math.hypot(x, z));
  return { x: Math.trunc(x * scale), z: Math.trunc(z * scale), boost };
}

// Same integer motion as server/game/boat.go. Geometry and tuning come from the shard.
function openWater({ halfWidth, halfDepth, islands }: Lagoon, x: number, z: number) {
  return (
    Math.abs(x) <= halfWidth &&
    Math.abs(z) <= halfDepth &&
    islands.every((i) => (x - i.x) ** 2 + (z - i.z) ** 2 >= i.radius ** 2)
  );
}

function move(boat: Skiff, input: Steering, lagoon: Lagoon): Skiff {
  const next = { ...boat };
  next.boosting = input.boost && next.charge >= 4 && (input.x !== 0 || input.z !== 0);
  const speed = next.boosting ? lagoon.boost : lagoon.cruise;
  if (next.boosting) next.charge -= 4;
  else if (!input.boost) next.charge = Math.min(100, next.charge + 2);
  next.vx = Math.trunc((2 * next.vx + Math.trunc((input.x * speed) / 100)) / 3);
  next.vz = Math.trunc((2 * next.vz + Math.trunc((input.z * speed) / 100)) / 3);
  if (openWater(lagoon, next.x + next.vx, next.z)) next.x += next.vx;
  else next.vx = 0;
  if (openWater(lagoon, next.x, next.z + next.vz)) next.z += next.vz;
  else next.vz = 0;
  return next;
}

/** Adapts per-player `gameHelm` (`SyncPlayerView`) into the single-owner view expected by `control` and `bindTable`. */
export function helmOwner(game: Game): SyncMapView<bigint, GameHelm> {
  const helm = game.playerVars.gameHelm;
  return {
    get size() {
      return helm.has() ? 1 : 0;
    },
    get tick() {
      return game.tick;
    },
    get tickRate() {
      return game.tickRate;
    },
    get receivedAt() {
      return game.maps.gameSkiff.receivedAt;
    },
    get elapsedTicks() {
      return game.maps.gameSkiff.elapsedTicks;
    },
    get jitterTicks() {
      return game.maps.gameSkiff.jitterTicks;
    },
    get(id: bigint) {
      const v = helm.get();
      return v && v.boatID === id ? v : undefined;
    },
    has(id: bigint) {
      return helm.get()?.boatID === id;
    },
    first() {
      return helm.get();
    },
    only() {
      return helm.get();
    },
    keys() {
      const v = helm.get();
      return (v ? [v.boatID] : [])[Symbol.iterator]();
    },
    values() {
      const v = helm.get();
      return (v ? [v] : [])[Symbol.iterator]();
    },
    entries() {
      const v = helm.get();
      return (v ? ([[v.boatID, v]] as [bigint, GameHelm][]) : [])[Symbol.iterator]();
    },
    [Symbol.iterator]() {
      return this.entries();
    },
    onChange(fn) {
      return helm.onChange((v) => {
        if (v) fn(v.boatID, "update", v);
      });
    },
    watch(fn: TableWatchHandler<bigint>) {
      return helm.onChange(() => fn(null, false));
    },
    sample() {
      return undefined;
    },
    forEach(fn) {
      const v = helm.get();
      if (v) fn(v, v.boatID, this);
    },
  };
}

export function pilot(game: Game, corrected?: (before: Skiff, after: Skiff) => void, reset?: () => void) {
  const round = () => game.vars.gameCourse.get()?.round ?? 0;
  return game.control({
    state: game.maps.gameSkiff,
    owner: helmOwner(game),
    through: (helm) => helm.cursor.through,
    resetKey: round,
    corrected,
    reset,
    simulate: (boat, input: Steering) => move(boat, input, game.vars.gameLagoon.get()!),
    send: (first, steps) => game.commands.gameDrive({ round: round(), first, steps }),
  });
}
