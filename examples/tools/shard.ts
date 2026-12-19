import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";

function playerURL(line: string) {
  const event: unknown = JSON.parse(line);
  if (event && typeof event === "object"
      && "event" in event && event.event === "ready"
      && "address" in event && typeof event.address === "string"
      && /^127\.0\.0\.1:[1-9]\d*$/.test(event.address)) {
    return "http://" + event.address;
  }
  throw new Error("Expected a ready event from world dev");
}

// The CLI owns the temporary snapshots and chooses an available port. Each
// example owns only its child process and the binary built from this checkout.
export async function startShard(game: string) {
  const dir = mkdtempSync(join(tmpdir(), `world-${game}-`));
  const binary = join(dir, process.platform === "win32" ? "world.exe" : "world");
  try {
    execFileSync("go", ["build", "-o", binary, "../cli/cmd/world"], { stdio: "inherit" });
    const child = spawn(binary, ["dev", "--ephemeral", "--json", "--no-debug", "--listen=127.0.0.1:0"], {
      cwd: game,
      env: {
        ...process.env,
        WORLD_SNAPSHOT_DIR: undefined,
        WORLD_MANAGEMENT_LISTEN: "127.0.0.1:0",
        LOG_LEVEL: process.env.LOG_LEVEL ?? "warn",
        OTEL_EXPORTER_OTLP_ENDPOINT: "",
        NATS_URL: "nats://127.0.0.1:1",
      },
      stdio: ["ignore", "pipe", "inherit"],
    });
    const stop = () => child.kill();
    process.once("exit", stop);
    const done = once(child, "close").finally(() => {
      process.off("exit", stop);
      rmSync(dir, { recursive: true, force: true });
    });
    const timeout = setTimeout(stop, 30000);
    const lines = createInterface({ input: child.stdout });
    try {
      const line = await Promise.race([once(lines, "line"), done.then(() => undefined)]);
      if (!line) throw new Error(`The ${game} shard did not start`);
      const baseUrl = playerURL(line[0]);
      return {
        baseUrl,
        async close() {
          stop();
          await done;
        },
      };
    } catch (error) {
      stop();
      await done;
      throw error;
    } finally {
      clearTimeout(timeout);
      lines.close();
      child.stdout.resume();
    }
  } catch (error) {
    rmSync(dir, { recursive: true, force: true });
    throw error;
  }
}
