import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";

function parseServingAddr(line: string): string | undefined {
  try {
    const entry: unknown = JSON.parse(line);
    if (
      entry &&
      typeof entry === "object" &&
      "message" in entry &&
      entry.message === "shard serving" &&
      "addr" in entry &&
      typeof entry.addr === "string"
    ) {
      return entry.addr;
    }
  } catch {
    // Non-JSON log line; keep waiting.
  }
  return undefined;
}

// Compile and launch a Slim v4 example shard binary directly on ephemeral loopback ports.
export async function startShard(game: string) {
  const dir = mkdtempSync(join(tmpdir(), `world-${game}-`));
  const binary = join(dir, process.platform === "win32" ? "shard.exe" : "shard");
  try {
    execFileSync("go", ["build", "-o", binary, `./${game}/server`], { stdio: "inherit" });
    const child = spawn(
      binary,
      [
        "--dev",
        "--addr",
        "127.0.0.1:0",
        "--admin-addr",
        "127.0.0.1:0",
        "--schema",
        `${game}/server/schema.json`,
      ],
      {
        stdio: ["ignore", "ignore", "pipe"],
      },
    );
    const stop = () => child.kill();
    process.once("exit", stop);
    const done = once(child, "close").finally(() => {
      process.off("exit", stop);
      rmSync(dir, { recursive: true, force: true });
    });
    const timeout = setTimeout(stop, 30000);
    const lines = createInterface({ input: child.stderr });
    try {
      let addr: string | undefined;
      for await (const line of lines) {
        addr = parseServingAddr(line);
        if (addr) break;
      }
      if (!addr) throw new Error(`The ${game} shard did not start`);
      const baseUrl = "http://" + addr;
      const wsUrl = "ws://" + addr + "/ws";
      return {
        baseUrl,
        wsUrl,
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
      child.stderr.resume();
    }
  } catch (error) {
    rmSync(dir, { recursive: true, force: true });
    throw error;
  }
}
