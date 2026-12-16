import { createServer } from "vite";
import { network } from "./network.ts";
import { sessionProxy } from "./proxy.ts";
import { browserGames } from "./projects.ts";
import { startShard } from "./shard.ts";

// Only this example owns the optional local process. An existing shard
// stays independent of Vite and can serve clients from other checkouts.
const game = process.argv[2];
if (!browserGames.includes(game)) throw new Error("Choose a browser game: " + browserGames.join(", "));
const address = process.env.WORLD_URL;
const shard = address ? undefined : await startShard(game);
const target = shard?.baseUrl ?? address;
if (!target) throw new Error("Missing shard URL");
let link: Awaited<ReturnType<typeof network>> | undefined;
async function close() {
  link?.close();
  await shard?.close();
}
try {
  const upload = Number(process.env.WORLD_UPLOAD_MS ?? 0);
  const download = Number(process.env.WORLD_DOWNLOAD_MS ?? 0);
  const jitter = Number(process.env.WORLD_JITTER_MS ?? 0);
  if ([upload, download, jitter].some((ms) => ms !== 0)) {
    link = await network(target, { upload, download, jitter });
    process.stdout.write(`Simulating ${upload} ms up, ${download} ms down, ±${jitter} ms jitter\n`);
  }
  const server = await createServer({
    root: `${game}/client/threejs`,
    server: { host: "127.0.0.1", proxy: sessionProxy(link?.baseUrl ?? target) },
    plugins: [{ name: "example-shard", closeBundle: close }],
  });
  await server.listen();
  server.printUrls();
  process.stdout.write("  Shard address  " + target + "\n");
  process.once("SIGINT", () => void server.close());
  process.once("SIGTERM", () => void server.close());
} catch (error) {
  await close();
  throw error;
}
