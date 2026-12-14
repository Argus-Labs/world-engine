import { sessionProxy } from "./proxy.ts";
import { createServer } from "vite";
import { startShard } from "./shard.ts";

// Only this example owns the optional local process. An existing shard
// stays independent of Vite and can serve clients from other checkouts.
const game = process.argv[2];
if (game !== "arcade" && game !== "arena") throw new Error("Choose arcade or arena");
const address = process.env.WORLD_URL;
const shard = address ? undefined : await startShard(game);
const target = shard?.baseUrl ?? address;
if (!target) throw new Error("Missing shard URL");
try {
  const server = await createServer({
    root: `${game}/client/threejs`,
    server: { host: "127.0.0.1", proxy: sessionProxy(target) },
    plugins: shard ? [{ name: "example-shard", closeBundle: shard.close }] : [],
  });
  await server.listen();
  server.printUrls();
  if (game === "arena") process.stdout.write("  Unity shard address  " + target + "\n");
  process.once("SIGINT", () => void server.close());
} catch (error) {
  await shard?.close();
  throw error;
}
