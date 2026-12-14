import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";

// The dev server and the integration tests each get a fresh local game.
export async function startShard(game: string) {
  const dir = mkdtempSync(join(tmpdir(), `world-${game}-`));
  const binary = join(dir, process.platform === "win32" ? "world.exe" : "world");
  try {
    execFileSync("go", ["build", "-o", binary, "../cli/cmd/world"], { stdio: "inherit" });
    // Use the same validated world.toml, package resolution and tick rate as the CLI.
    const child = spawn(binary, ["dev", "--no-debug"], {
      cwd: game,
      env: {
        ...process.env,
        WORLD_LISTEN: "127.0.0.1:0",
        WORLD_MANAGEMENT_LISTEN: "127.0.0.1:0",
        WORLD_JOURNAL_DIR: join(dir, "journal"),
        LOG_FORMAT: "json",
        OTEL_EXPORTER_OTLP_ENDPOINT: "",
        NATS_URL: "nats://127.0.0.1:1",
      },
      stdio: ["ignore", "pipe", "inherit"],
    });
    const done = once(child, "close");
    const stop = () => child.kill();
    process.once("exit", stop);
    const timeout = setTimeout(stop, 30000);
    const lines = createInterface({ input: child.stdout });
    for await (const line of lines) {
      if (!line.includes("shard is serving")) continue;
      const { address } = JSON.parse(line);
      clearTimeout(timeout);
      child.stdout.resume();
      return {
        baseUrl: "http://" + address,
        async close() {
          stop();
          await done;
          process.off("exit", stop);
          rmSync(dir, { recursive: true, force: true });
        },
      };
    }
    clearTimeout(timeout);
    throw new Error(`The ${game} shard did not start`);
  } catch (error) {
    rmSync(dir, { recursive: true, force: true });
    throw error;
  }
}
