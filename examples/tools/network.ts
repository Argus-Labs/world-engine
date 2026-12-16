import { createServer, request } from "node:http";
import { once } from "node:events";

type Conditions = { delay?: number; upload?: number; download?: number; jitter?: number; seed?: number };

// HTTP/1.1 Connect test transport. Delay each direction independently, preserving
// response byte order. A fixed seed reproduces the sequence of jitter values.
export async function network(
  target: string,
  { delay = 0, upload = delay, download = delay, jitter = 0, seed = 1 }: Conditions = {},
) {
  for (const ms of [upload, download, jitter]) {
    if (!Number.isFinite(ms) || ms < 0 || ms > 60_000) throw new RangeError("Delays must be within 0–60000 ms");
  }
  let sends = 0;
  let cutAt = Infinity;
  const latency = (ms: number) => {
    seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
    return Math.max(0, ms + jitter * (seed / 0x80000000 - 1));
  };
  const proxy = createServer((req, res) => {
    const subscription = req.url?.endsWith("/Subscribe");
    // Independent timers with the same deadline can fire in either order.
    // A reliable stream can bunch chunks together, but must deliver the bytes FIFO.
    const queued: { due: number; run: () => void }[] = [];
    let timer: NodeJS.Timeout | undefined;
    function drain() {
      timer = undefined;
      while (queued.length && !res.destroyed) {
        const { due, run } = queued[0];
        const wait = due - performance.now();
        if (wait > 0) {
          timer = setTimeout(drain, Math.ceil(wait));
          return;
        }
        queued.shift();
        run();
      }
    }
    function later(run: () => void, ms = download) {
      if (res.destroyed) return;
      queued.push({ due: performance.now() + latency(ms), run });
      if (!timer) drain();
    }
    if (!subscription) sends++;
    const upstream = request(target + req.url, { headers: req.headers, method: req.method }, (response) => {
      res.writeHead(response.statusCode ?? 500, response.headers);
      response.on("data", (chunk) => {
        if (subscription && sends >= cutAt) {
          cutAt = Infinity;
          res.destroy();
        } else later(() => res.write(chunk));
      });
      response.on("end", () => later(() => res.end()));
      response.on("error", () => res.destroy());
    });
    upstream.on("error", () => res.destroy());
    res.on("close", () => {
      clearTimeout(timer);
      queued.length = 0;
      upstream.destroy();
    });
    later(() => req.pipe(upstream), upload);
  });
  proxy.listen(0, "127.0.0.1");
  await once(proxy, "listening");
  const address = proxy.address();
  if (!address || typeof address === "string") throw new Error("Expected TCP");
  return {
    baseUrl: "http://127.0.0.1:" + address.port,
    get sends() {
      return sends;
    },
    dropAfterNextSend() {
      cutAt = sends + 1;
    },
    disconnect() {
      proxy.closeAllConnections();
    },
    close() {
      proxy.closeAllConnections();
      proxy.close();
    },
  };
}
