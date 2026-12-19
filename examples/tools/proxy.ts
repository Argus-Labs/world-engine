import type { ProxyOptions } from "vite";

export function sessionProxy(target: string): Record<string, ProxyOptions> {
  return {
    "/worldengine.world.v3.SessionService/": {
      target,
      configure(proxy) {
        // A truncated upstream Subscribe must also end the browser's response.
        // Otherwise fetch keeps waiting and the SDK never gets to reconnect.
        proxy.on("proxyRes", (upstream, _, downstream) => {
          upstream.on("aborted", () => downstream.destroy());
          downstream.on("close", () => upstream.destroy());
        });
      },
    },
  };
}
