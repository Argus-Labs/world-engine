// Forward the same world gen flags to every example, including --check in CI.
import { execFileSync } from "node:child_process";
import { projects } from "./projects.ts";

for (const project of projects) {
  execFileSync("go", ["run", "../cli/cmd/world", "gen", "-C", project, ...process.argv.slice(2)], {
    stdio: "inherit",
  });
}
