import type { ProxyOptions } from "vite";

export function sessionProxy(target: string): Record<string, ProxyOptions> {
  return {
    "/ws": {
      target,
      ws: true,
    },
  };
}
