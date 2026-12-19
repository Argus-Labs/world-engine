import { createServer, connect as tcpConnect, type Socket } from "node:net";
import { once } from "node:events";

type Conditions = { delay?: number; upload?: number; download?: number; jitter?: number; seed?: number };

// Transparent TCP proxy supporting HTTP + WebSocket upgrades with per-direction FIFO latency and disconnect injection.
export async function network(
  target: string,
  { delay = 0, upload = delay, download = delay, jitter = 0, seed = 1 }: Conditions = {},
) {
  for (const ms of [upload, download, jitter]) {
    if (!Number.isFinite(ms) || ms < 0 || ms > 60_000) throw new RangeError("Delays must be within 0–60000 ms");
  }
  const parsed = new URL(target);
  const host = parsed.hostname;
  const port = Number(parsed.port || (parsed.protocol === "https:" || parsed.protocol === "wss:" ? 443 : 80));
  const sockets = new Set<Socket>();

  const latency = (ms: number) => {
    seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
    return Math.max(0, ms + jitter * (seed / 0x80000000 - 1));
  };

  function pipeDelayed(from: Socket, to: Socket, baseMs: number) {
    if (baseMs === 0 && jitter === 0) {
      from.pipe(to);
      return;
    }
    const queued: { due: number; chunk: Buffer }[] = [];
    let timer: NodeJS.Timeout | undefined;
    const drain = () => {
      timer = undefined;
      while (queued.length && !to.destroyed) {
        const wait = queued[0].due - performance.now();
        if (wait > 0) {
          timer = setTimeout(drain, Math.ceil(wait));
          return;
        }
        to.write(queued.shift()!.chunk);
      }
    };
    from.on("data", (chunk: Buffer) => {
      if (to.destroyed) return;
      queued.push({ due: performance.now() + latency(baseMs), chunk: Buffer.from(chunk) });
      if (!timer) drain();
    });
    from.on("end", () => {
      const wait = queued.length ? Math.max(0, queued[queued.length - 1].due - performance.now()) : 0;
      setTimeout(() => {
        if (!to.destroyed) to.end();
      }, Math.ceil(wait));
    });
    to.on("close", () => {
      clearTimeout(timer);
      queued.length = 0;
    });
  }

  const server = createServer((client) => {
    const upstream = tcpConnect(port, host);
    sockets.add(client);
    sockets.add(upstream);
    const cleanup = () => {
      sockets.delete(client);
      sockets.delete(upstream);
      client.destroy();
      upstream.destroy();
    };
    client.on("error", cleanup);
    upstream.on("error", cleanup);
    client.on("close", cleanup);
    upstream.on("close", cleanup);
    pipeDelayed(client, upstream, upload);
    pipeDelayed(upstream, client, download);
  });

  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  const address = server.address();
  if (!address || typeof address === "string") throw new Error("Expected TCP");

  return {
    baseUrl: "http://127.0.0.1:" + address.port,
    wsUrl: "ws://127.0.0.1:" + address.port + "/ws",
    disconnect() {
      for (const s of sockets) s.destroy();
      sockets.clear();
    },
    close() {
      for (const s of sockets) s.destroy();
      sockets.clear();
      server.close();
    },
  };
}
