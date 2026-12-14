import { existsSync, globSync } from "node:fs";
import { dirname } from "node:path";

// Only direct children of examples/ can be launched as projects.
export const projects = globSync("*/world.toml")
  .sort()
  .map((file) => dirname(file));
export const browserGames = projects.filter((name) => existsSync(`${name}/client/threejs/index.html`));
