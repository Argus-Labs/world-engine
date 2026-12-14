import { create, toBinary, type Message, type MessageInitShape } from "@bufbuild/protobuf";
import { fileDesc, messageDesc } from "@bufbuild/protobuf/codegenv2";
import { base64Decode } from "@bufbuild/protobuf/wire";
import { createClient } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { SessionService } from "@argus-labs/proto/worldengine/world/v2/session_pb.js";
import {
  GoodbyeReason,
  HelloStatus,
  ReplyCode,
  type Reply,
} from "@argus-labs/proto/worldengine/world/v2/frame_pb.js";
import { Mirror } from "./mirror.js";

export type { Message };
export { ReplyCode };

export type ConnectOptions = {
  /** Defaults to the browser origin, with the session service behind a streaming proxy. */
  baseUrl?: string;
  signal?: AbortSignal;
  onFrame?: (tick: bigint, reset: boolean) => void;
} & ({ devPlayer: string; gameToken?: never } | { gameToken: string; devPlayer?: never });

type Schema = { protocolEpoch: number; schemaHash: string; descriptor: string };
type Command = { typeId: number; payload: Uint8Array; seq: bigint };
type Pending = { resolve: () => void; reject: (error: Error) => void };

export class CommandError extends Error {
  constructor(
    readonly code: ReplyCode,
    message: string,
  ) {
    super(message || ReplyCode[code] || "Unknown reply");
  }
}

// Subscribe delivers the actual command result. A successful Send only acknowledges receipt.
class Session extends Mirror {
  private pending = new Map<bigint, Pending>();
  private sequence = 1n;
  private queued: Command[] = [];
  private sending = false;
  private stopped?: Error;

  constructor(
    schema: Schema,
    private send: (commands: Command[]) => Promise<void>,
    private fail: (error: Error) => void,
  ) {
    super(fileDesc(schema.descriptor));
  }

  command<T extends Message>(typeId: number, index: number) {
    const schema = messageDesc<T>(this.file, index);
    return async (input: MessageInitShape<typeof schema>) => {
      if (this.stopped) throw this.stopped;
      const oldest = this.pending.keys().next().value;
      if (oldest !== undefined && this.sequence - oldest >= 128n)
        throw new Error("Waiting for earlier commands");
      if (this.sequence > 0xffffffffn) throw new Error("Reconnect to start a new command sequence");
      const payload = toBinary(schema, create(schema, input));
      const seq = this.sequence++;
      return new Promise<void>((resolve, reject) => {
        this.pending.set(seq, { resolve, reject });
        this.queued.push({ seq, typeId, payload });
        if (!this.sending) {
          this.sending = true;
          queueMicrotask(() => this.flush());
        }
      });
    };
  }

  private async flush() {
    try {
      while (this.queued.length) await this.send(this.queued.splice(0));
    } catch (error) {
      this.fail(error instanceof Error ? error : new Error(String(error)));
    } finally {
      this.sending = false;
    }
  }

  reply(result: Reply) {
    const pending = this.pending.get(result.seq);
    this.pending.delete(result.seq);
    if (result.code === ReplyCode.OK) pending?.resolve();
    else pending?.reject(new CommandError(result.code, result.message));
  }

  stop(error: Error) {
    this.stopped = error;
    for (const pending of this.pending.values()) pending.reject(error);
    this.pending.clear();
    this.queued = [];
  }
}

// Used by world gen. Resolves only when all parts of the initial baseline are available.
export async function openShard<T extends object>(
  options: ConnectOptions,
  schema: Schema,
  bind: (session: Session) => T,
) {
  const baseUrl = options.baseUrl ?? globalThis.location?.origin;
  if (!baseUrl) throw new Error("Set baseUrl when connecting outside the browser");
  const client = createClient(
    SessionService,
    createConnectTransport({
      baseUrl,
      useBinaryFormat: true,
    }),
  );
  const headers = new Headers();
  if (options.gameToken) headers.set("Authorization", "Bearer " + options.gameToken);
  else if (options.devPlayer) headers.set("X-Player-Id", options.devPlayer);
  else throw new Error("A dev player or game token is required");

  const controller = new AbortController();
  const call = { headers, signal: controller.signal };
  let token: Uint8Array | undefined;
  let finish!: (error?: Error) => void;
  const closed = new Promise<Error | undefined>((resolve) => {
    finish = resolve;
  });
  const session = new Session(
    schema,
    async (commands) => {
      await client.send({ commands, reconnectToken: token }, call);
    },
    stop,
  );
  const game = bind(session);
  const close = () => stop();
  function stop(error?: Error) {
    if (controller.signal.aborted) return;
    options.signal?.removeEventListener("abort", close);
    controller.abort();
    session.stop(error ?? new Error("Session closed"));
    finish(error);
  }

  options.signal?.throwIfAborted();
  options.signal?.addEventListener("abort", close, { once: true });
  return new Promise<T & { readonly tick: bigint; close: () => void; closed: typeof closed }>(
    (resolve, reject) => {
      closed.then((error) => reject(error ?? new Error("Connection cancelled")));
      async function receive() {
        const hello = { protocolEpoch: schema.protocolEpoch, schemaHash: base64Decode(schema.schemaHash) };
        for await (const { kind } of client.subscribe({ hello }, call)) {
          if (controller.signal.aborted) return;
          if (kind.case === undefined) continue;
          if (kind.case === "hello") {
            if (
              token ||
              kind.value.status !== HelloStatus.OK ||
              kind.value.protocolEpoch !== schema.protocolEpoch
            )
              throw new Error(kind.value.message || "Incompatible world schema");
            token = kind.value.reconnectToken;
            continue;
          }
          if (!token) throw new Error("Expected a server hello");
          if (kind.case === "goodbye")
            throw new Error(kind.value.message || GoodbyeReason[kind.value.reason] || "Session ended");
          if (kind.case === "baseline") {
            session.baseline(kind.value);
            if (kind.value.more) continue;
            resolve({
              ...game,
              get tick() {
                return session.tick ?? 0n;
              },
              close,
              closed,
            });
          } else session.frame(kind.value, (result) => session.reply(result));
          options.onFrame?.(kind.value.tick, kind.case === "tick" && kind.value.reset);
        }
        throw new Error("World stream ended");
      }
      receive().catch(stop);
    },
  );
}
