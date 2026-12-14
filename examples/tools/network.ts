import { createServer, request } from "node:http";
import { once } from "node:events";

// HTTP/1.1 Connect test transport. Delay each direction independently, preserving
// response byte order. A fixed seed reproduces the sequence of jitter values.
export async function network(target: string, { delay = 0, jitter = 0, seed = 1 } = {}) {
  let sends = 0;
  let cutAt = Infinity;
  const latency = () => {
    seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
    return Math.max(0, delay + jitter * (seed / 0x80000000 - 1));
  };
  const proxy = createServer((req, res) => {
    const subscription = req.url?.endsWith("/Subscribe");
    const timers = new Set<NodeJS.Timeout>();
    let next = 0;
    function later(fn: () => void) {
      const now = performance.now();
      next = Math.max(next, now + latency());
      const timer = setTimeout(() => {
        timers.delete(timer);
        if (!res.destroyed) fn();
      }, next - now);
      timers.add(timer);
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
      for (const timer of timers) clearTimeout(timer);
      upstream.destroy();
    });
    later(() => req.pipe(upstream));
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
