// Install the packed SDK into a Vite game outside the workspace. A local file
// link would also see undeclared dependencies installed for SDK development.
import { execFileSync } from "node:child_process";
import { cpSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const game = mkdtempSync(join(tmpdir(), "world-consumer-"));
function npm(cwd, ...args) {
  execFileSync(process.execPath, [process.env.npm_execpath, ...args], { cwd, stdio: "inherit" });
}

try {
  const sdk = JSON.parse(readFileSync("package.json", "utf8"));
  const app = JSON.parse(readFileSync("../../examples/package.json", "utf8"));
  npm(process.cwd(), "pack", "--pack-destination", game);
  cpSync("../../examples/arena/client/threejs", game, {
    recursive: true,
    filter: (path) => !path.endsWith("dist") && !path.endsWith("node_modules"),
  });
  app.dependencies[sdk.name] = "file:argus-labs-world-" + sdk.version + ".tgz";
  app.scripts = { build: "tsc --noEmit && vite build" };
  writeFileSync(join(game, "package.json"), JSON.stringify(app));
  const config = JSON.parse(readFileSync("../../examples/tsconfig.json", "utf8"));
  writeFileSync(join(game, "tsconfig.json"), JSON.stringify({ compilerOptions: config.compilerOptions }));
  npm(game, "install", "--no-audit", "--no-fund");
  npm(game, "run", "build");
  cpSync("../../tests/conformance/typescript", join(game, "conformance"), { recursive: true });
  cpSync("../../tests/conformance/corpus/synthetic.golden", join(game, "synthetic.golden"));
  execFileSync(process.execPath, ["--test", "conformance/synthetic.test.mjs"], {
    cwd: game,
    stdio: "inherit",
  });
} finally {
  rmSync(game, { recursive: true, force: true });
}
