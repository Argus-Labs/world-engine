/** Callbacks delivered by a {@link Transport} to {@link ShardSession}. */
export interface TransportHandlers {
  onOpen: () => void;
  onMessage: (data: Uint8Array) => void;
  onClose: (code: number, reason: string) => void;
  onError: (err: unknown) => void;
}

/** Thin binary message transport abstraction (WebSocket in production, fake in tests). */
export interface Transport {
  connect(url: string, handlers: TransportHandlers): void;
  send(data: Uint8Array): void;
  close(code?: number, reason?: string): void;
}

/** Standard browser / Node 22+ `WebSocket` implementation of {@link Transport}. */
export class WebSocketTransport implements Transport {
  private ws?: WebSocket;

  connect(url: string, handlers: TransportHandlers): void {
    this.detach();

    const ws = new WebSocket(url);
    ws.binaryType = "arraybuffer";
    this.ws = ws;

    ws.onopen = () => {
      if (this.ws !== ws) return;
      handlers.onOpen();
    };

    ws.onmessage = (event: MessageEvent) => {
      if (this.ws !== ws) return;
      const payload: unknown = event.data;
      if (payload instanceof ArrayBuffer) {
        handlers.onMessage(new Uint8Array(payload));
      } else if (ArrayBuffer.isView(payload)) {
        handlers.onMessage(new Uint8Array(payload.buffer, payload.byteOffset, payload.byteLength));
      } else if (typeof Blob !== "undefined" && payload instanceof Blob) {
        void payload.arrayBuffer().then(
          (buf) => {
            if (this.ws === ws) handlers.onMessage(new Uint8Array(buf));
          },
          (err: unknown) => {
            if (this.ws === ws) handlers.onError(err);
          },
        );
      } else {
        handlers.onError(new Error("WebSocketTransport received non-binary message"));
      }
    };

    ws.onclose = (event: CloseEvent) => {
      if (this.ws !== ws) return;
      this.ws = undefined;
      handlers.onClose(event.code, event.reason);
    };

    ws.onerror = (event: Event) => {
      if (this.ws !== ws) return;
      handlers.onError(event);
    };
  }

  send(data: Uint8Array): void {
    const ws = this.ws;
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      throw new Error("WebSocket is not open");
    }
    ws.send(data);
  }

  close(code?: number, reason?: string): void {
    const ws = this.ws;
    if (!ws) return;
    this.ws = undefined;
    ws.onopen = null;
    ws.onmessage = null;
    ws.onclose = null;
    ws.onerror = null;
    if (ws.readyState === WebSocket.CONNECTING || ws.readyState === WebSocket.OPEN) {
      try {
        if (code !== undefined && (code === 1000 || (code >= 3000 && code <= 4999))) {
          ws.close(code, reason);
        } else {
          ws.close();
        }
      } catch {
        // Ignore close errors while tearing down socket.
      }
    }
  }

  private detach(): void {
    const prev = this.ws;
    if (!prev) return;
    this.ws = undefined;
    prev.onopen = null;
    prev.onmessage = null;
    prev.onclose = null;
    prev.onerror = null;
    if (prev.readyState === WebSocket.CONNECTING || prev.readyState === WebSocket.OPEN) {
      try {
        prev.close();
      } catch {
        // Ignore close errors while tearing down an old socket.
      }
    }
  }
}
