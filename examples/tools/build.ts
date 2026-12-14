import { build } from "vite";
import { browserGames } from "./projects.ts";

for (const game of browserGames) {
  await build({ root: `${game}/client/threejs` });
}
