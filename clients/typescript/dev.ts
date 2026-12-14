import { createServer } from "vite";
import { startShard } from "./shard.ts";

// Only this example owns the optional local process. An existing shard
// stays independent of Vite and can serve clients from other checkouts.
const address = process.env.WORLD_URL;
const shard = address ? undefined : await startShard();
const target = shard?.baseUrl ?? address;
if (!target) throw new Error("Missing shard URL");
try {
  const server = await createServer({
    root: "arcade",
    server: { host: "127.0.0.1", proxy: { "/worldengine.world.v2.SessionService/": target } },
    plugins: shard ? [{ name: "arcade-shard", closeBundle: shard.close }] : [],
  });
  await server.listen();
  server.printUrls();
  process.once("SIGINT", () => void server.close());
} catch (error) {
  await shard?.close();
  throw error;
}
