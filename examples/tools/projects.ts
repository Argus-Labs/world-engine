import { existsSync, globSync } from "node:fs";
import { dirname } from "node:path";

// Only direct children of examples/ with a server/main.go can be launched as projects.
export const projects = globSync("*/server/main.go")
  .sort()
  .map((file) => dirname(dirname(file)));
export const browserGames = projects.filter((name) => existsSync(`${name}/client/threejs/index.html`));
