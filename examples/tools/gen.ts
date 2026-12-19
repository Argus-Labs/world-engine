// Forward world gen flags (including --check in CI) to every example.
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";
import { projects } from "./projects.ts";

const extra = process.argv.slice(2);

for (const project of projects) {
  const args = [
    "run",
    "../cli/cmd/world",
    "gen",
    "--pkg",
    `./${project}/server`,
    "--schema",
    `${project}/server/schema.json`,
    "--ts",
    `${project}/client/threejs/generated/game.gen.ts`,
  ];
  if (existsSync(`${project}/client/unity`)) {
    args.push(
      "--cs",
      `${project}/client/unity/Generated/Game.g.cs`,
      "--cs-namespace",
      "Shard.Game",
      "--cs-class",
      "Game",
    );
  }
  args.push(...extra);
  execFileSync("go", args, { stdio: "inherit" });
}
