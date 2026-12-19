import type { Payloads, connect } from "./generated/game.gen.ts";

export type Game = Awaited<ReturnType<typeof connect>>;
export type Skiff = Payloads["game.Skiff"];
export type Lagoon = Payloads["game.Lagoon"];
export type Course = Payloads["game.Course"];
export type Steering = Pick<Payloads["game.Drive"]["Steps"][number], "X" | "Z" | "Boost">;

export function steer(x: number, z: number, boost = false): Steering {
  const scale = 100 / Math.max(1, Math.hypot(x, z));
  return { X: Math.trunc(x * scale), Z: Math.trunc(z * scale), Boost: boost };
}

// Same integer motion as server/game/boat.go. Geometry and tuning come from the shard.
function openWater({ HalfWidth, HalfDepth, Islands }: Lagoon, x: number, z: number) {
  return (
    Math.abs(x) <= HalfWidth &&
    Math.abs(z) <= HalfDepth &&
    Islands.every((i) => (x - i.X) ** 2 + (z - i.Z) ** 2 >= i.Radius ** 2)
  );
}

function move(boat: Skiff, input: Steering, lagoon: Lagoon): Skiff {
  const next = { ...boat };
  next.Boosting = input.Boost && next.Charge >= 4 && (input.X !== 0 || input.Z !== 0);
  const speed = next.Boosting ? lagoon.Boost : lagoon.Cruise;
  if (next.Boosting) next.Charge -= 4;
  else if (!input.Boost) next.Charge = Math.min(100, next.Charge + 2);
  next.VX = Math.trunc((2 * next.VX + Math.trunc((input.X * speed) / 100)) / 3);
  next.VZ = Math.trunc((2 * next.VZ + Math.trunc((input.Z * speed) / 100)) / 3);
  if (openWater(lagoon, next.X + next.VX, next.Z)) next.X += next.VX;
  else next.VX = 0;
  if (openWater(lagoon, next.X, next.Z + next.VZ)) next.Z += next.VZ;
  else next.VZ = 0;
  return next;
}

export function pilot(game: Game, corrected?: (before: Skiff, after: Skiff) => void, reset?: () => void) {
  const round = () => game.singletons.Course().Round;
  return game.control({
    state: game.tables.Skiff,
    owner: game.tables.Helm,
    through: (helm) => helm.Cursor?.Through ?? 0,
    resetKey: round,
    corrected,
    reset,
    simulate: (boat, input: Steering) => move(boat, input, game.singletons.Lagoon()),
    send: (First, Steps) => game.commands.Drive({ Round: round(), First, Steps }, { retryOnReconnect: false }),
  });
}
