// Forward the same world gen flags to every example, including --check in CI.
import { execFileSync } from "node:child_process";
import { globSync } from "node:fs";
import { dirname } from "node:path";

for (const config of globSync("*/world.toml").sort()) {
  execFileSync("go", ["run", "../cli/cmd/world", "gen", "-C", dirname(config), ...process.argv.slice(2)], {
    stdio: "inherit",
  });
}
