import { createServer } from "vite";
import { startShard } from "./shard.ts";

const shard = await startShard();
try {
  const server = await createServer({
    root: "arcade",
    server: { host: "127.0.0.1", proxy: { "/worldengine.world.v2.SessionService/": shard.baseUrl } },
    plugins: [{ name: "arcade-shard", closeBundle: shard.close }],
  });
  await server.listen();
  server.printUrls();
  process.once("SIGINT", () => void server.close());
} catch (error) {
  await shard.close();
  throw error;
}
