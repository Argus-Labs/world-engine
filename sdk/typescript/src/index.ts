import { create, toBinary, type Message, type MessageInitShape } from "@bufbuild/protobuf";
import { fileDesc, messageDesc } from "@bufbuild/protobuf/codegenv2";
import { base64Decode } from "@bufbuild/protobuf/wire";
import { Code, ConnectError, createClient } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { SessionService } from "./proto/worldengine/world/v2/session_pb.js";
import { GoodbyeReason, HelloStatus, ReplyCode, type Reply } from "./proto/worldengine/world/v2/frame_pb.js";
import { control, type ControlOptions } from "./control.js";
import { Mirror } from "./mirror.js";
import type { Limits } from "./payload.js";

export type { Message, ControlOptions };
export { FixedStepClock, type NetworkClock } from "./clock.js";
export type { Sample, TableView } from "./mirror.js";
export { ReplyCode };

export type ConnectOptions = {
  /** Defaults to the browser origin, with the session service behind a streaming proxy. */
  baseUrl?: string;
  signal?: AbortSignal;
  /** Time for a complete baseline, upload or command reply per connection. Default 15s, 0 disables. */
  requestTimeoutMs?: number;
  /** Retry interrupted sessions after the first complete baseline. */
  reconnect?: boolean;
  onStatus?: (status: "connected" | "reconnecting") => void;
  onFrame?: (tick: bigint, reset: boolean) => void;
} & (
  | { devPlayer: string; gameToken?: never }
  | {
      /** A token or a provider called before each Subscribe and Send. Keep the same player throughout. */
      gameToken: string | ((signal: AbortSignal) => string | Promise<string>);
      devPlayer?: never;
    }
);

type Schema = { protocolEpoch: number; schemaHash: string; descriptor: string; limits?: Limits };
type Command = { typeId: number; payload: Uint8Array; seq: bigint };
type Pending = { retry: boolean; sent: number; command: Command; resolve: () => void; reject: (error: Error) => void };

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
  get online() { return this.transport !== undefined; }
  get uploading() { return this.sending; }
  private sequence = 1n;
  private queued: Command[] = [];
  private sending = false;
  private stopped?: Error;
  private transport?: (commands: Command[]) => Promise<void>;

  attach(send: (commands: Command[]) => Promise<void>) {
    this.transport = send;
    this.queued = Array.from(this.pending.values(), (p) => {
      p.sent = this.timing.now();
      return p.command;
    });
    this.schedule();
  }

  detach() {
    this.transport = undefined;
    for (const [seq, pending] of this.pending) {
      if (!pending.retry) {
        this.pending.delete(seq);
        pending.reject(new Error("Input expired on disconnect"));
      }
    }
    this.sending = false;
    this.queued = [];
  }

  resetSequence() {
    this.sequence = 1n;
    this.rejectPending(new Error("The shard forgot the session. Command outcome is unknown."));
  }

  command<T extends Message>(typeId: number, index: number) {
    const schema = messageDesc<T>(this.file, index);
    const check = this.checks(schema);
    return async (input: MessageInitShape<typeof schema>, options?: { retryOnReconnect?: boolean }) => {
      if (this.stopped) throw this.stopped;
      if (!this.transport) throw new Error("Session reconnecting");
      const oldest = this.oldestSequence;
      if (oldest !== undefined && this.sequence - oldest >= 128n)
        throw new Error("Waiting for earlier commands");
      if (this.sequence > 0xffffffffn) throw new Error("Reconnect to start a new command sequence");
      const payload = toBinary(schema, create(schema, input));
      check(payload);
      const seq = this.sequence++;
      return new Promise<void>((resolve, reject) => {
        const command = { seq, typeId, payload };
        this.pending.set(seq, { retry: options?.retryOnReconnect ?? true, sent: this.timing.now(), command, resolve, reject });
        this.queued.push(command);
        this.schedule();
      });
    };
  }

  private schedule() {
    const send = this.transport;
    if (!send || this.sending || !this.queued.length) return;
    this.sending = true;
    queueMicrotask(async () => {
      while (this.transport === send && this.queued.length) await send(this.queued.splice(0));
      if (this.transport === send) this.sending = false;
    });
  }

  get pendingCommands() { return this.pending.size; }
  get oldestSequence() { return this.pending.keys().next().value; }

  get oldestPendingAgeMs() {
    const first = this.pending.values().next().value;
    return first && this.timing.now() - first.sent;
  }

  reply(result: Reply) {
    const pending = this.pending.get(result.seq);
    if (pending) this.timing.reply(pending.sent);
    this.pending.delete(result.seq);
    if (result.code === ReplyCode.OK) pending?.resolve();
    else pending?.reject(new CommandError(result.code, result.message));
  }

  stop(error: Error) {
    this.stopped = error;
    this.detach();
    this.rejectPending(error);
  }

  private rejectPending(error: Error) {
    for (const pending of this.pending.values()) pending.reject(error);
    this.pending.clear();
    this.queued = [];
  }
}

function retryable(error: unknown) {
  return (
    error instanceof ConnectError &&
    [Code.Unavailable, Code.Unknown, Code.DeadlineExceeded, Code.Canceled].includes(error.code)
  );
}

function pause(ms: number, signal: AbortSignal) {
  return new Promise<void>((resolve) => {
    function done() {
      clearTimeout(timer);
      signal.removeEventListener("abort", done);
      resolve();
    }
    const timer = setTimeout(done, ms);
    signal.addEventListener("abort", done, { once: true });
  });
}

function keepsSequence(a: Uint8Array, b: Uint8Array, changedEpoch: boolean) {
  return (!changedEpoch || a.length > 0) && a.length === b.length && a.every((value, i) => value === b[i]);
}

async function request(options: ConnectOptions, signal: AbortSignal) {
  const headers = new Headers();
  if (options.gameToken !== undefined) {
    const source = options.gameToken;
    const value = typeof source === "function" ? await source(signal) : source;
    if (!value?.trim()) throw new Error("A non-empty game token is required");
    headers.set("Authorization", "Bearer " + value);
  } else if (options.devPlayer) {
    headers.set("X-Player-Id", options.devPlayer);
  } else throw new Error("A dev player or game token is required");
  signal.throwIfAborted();
  return { headers, signal };
}

// A Subscribe is ready only after the entire baseline, not the response
// headers. Send acknowledges receipt, while the actual result travels back
// on Subscribe. A later upload must never extend an earlier reply deadline.
function streamAttempt(timeoutMs: number, session: Session) {
  const controller = new AbortController();
  const { signal } = controller;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let replyTimer: ReturnType<typeof setTimeout> | undefined;
  const clearDeadline = () => clearTimeout(timer);
  const aborted = new Promise<never>((_, reject) => {
    signal.addEventListener(
      "abort",
      () => {
        clearDeadline();
        clearTimeout(replyTimer);
        reject(signal.reason);
      },
      { once: true },
    );
  });
  function deadline(error?: Error) {
    clearDeadline();
    if (timeoutMs) {
      timer = setTimeout(
        () => controller.abort(error ?? new ConnectError("World request timed out", Code.DeadlineExceeded)),
        timeoutMs,
      );
    }
  }
  // Only one timer per stream, even if a render submitted many commands.
  function watchReplies() {
    if (!timeoutMs || replyTimer !== undefined || !session.online || signal.aborted) return;
    const age = session.oldestPendingAgeMs;
    if (age === undefined) return;
    const remaining = timeoutMs - age;
    if (remaining <= 0) {
      controller.abort(new ConnectError("World command reply timed out", Code.DeadlineExceeded));
      return;
    }
    replyTimer = setTimeout(() => {
      replyTimer = undefined;
      watchReplies();
    }, Math.ceil(remaining));
  }

  return { signal, aborted, deadline, clearDeadline, watchReplies, abort: (reason?: unknown) => controller.abort(reason) };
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
  const timeoutMs = options.requestTimeoutMs ?? 15_000;
  if (!Number.isInteger(timeoutMs) || timeoutMs < 0 || timeoutMs > 0x7fffffff)
    throw new RangeError("requestTimeoutMs must be an integer from 0 to 2147483647");

  const controller = new AbortController();
  const session = new Session(fileDesc(schema.descriptor), undefined, schema.limits);
  const game = bind(session);
  let epoch = 0n;
  let token: Uint8Array | undefined;
  let reconnectAttempt = 0n;
  let resetAtBaseline = false;
  let attempt: ReturnType<typeof streamAttempt> | undefined;
  let finish!: (error?: Error) => void;
  const closed = new Promise<Error | undefined>((resolve) => {
    finish = resolve;
  });
  const close = () => stop();
  function stop(error?: Error) {
    if (controller.signal.aborted) return;
    options.signal?.removeEventListener("abort", close);
    controller.abort();
    attempt?.abort();
    session.stop(error ?? new Error("Session closed"));
    finish(error);
  }
  options.signal?.throwIfAborted();
  options.signal?.addEventListener("abort", close, { once: true });

  let ready!: () => void;
  const initial = new Promise<void>((resolve, reject) => {
    ready = resolve;
    closed.then((error) => reject(error ?? new Error("Connection cancelled")));
  });
  let connected = false;
  let failures = 0;
  let liveSince: number | undefined;
  let replayed: bigint | undefined;

  async function receive(stream: ReturnType<typeof streamAttempt>) {
    stream.deadline();
    const call = await request(options, stream.signal);
    const hello = {
      protocolEpoch: schema.protocolEpoch,
      schemaHash: base64Decode(schema.schemaHash),
      streamEpoch: epoch,
      reconnectToken: token,
      reconnectAttempt: token?.length ? ++reconnectAttempt : 0n,
    };
    let accepted = false;
    let live = false;
    async function send(commands: Command[]) {
      stream.deadline();
      stream.watchReplies();
      try {
        const sendCall = await request(options, stream.signal);
        await client.send({ commands, reconnectToken: token }, sendCall);
        stream.clearDeadline();
      } catch (error) {
        if (stream.signal.aborted) return;
        session.detach();
        // Give Subscribe time to distinguish a replaced session from a lost one.
        if (error instanceof ConnectError && error.code === Code.FailedPrecondition) {
          stream.deadline(error);
          return;
        }
        stream.abort(error);
      }
    }
    for await (const { kind } of client.subscribe({ hello }, call)) {
      stream.signal.throwIfAborted();
      if (kind.case === undefined) continue;
      if (kind.case === "hello") {
        const h = kind.value;
        if (accepted || h.status !== HelloStatus.OK || h.protocolEpoch !== schema.protocolEpoch)
          throw new Error(h.message || "Incompatible world schema");
        const changedEpoch = epoch !== h.streamEpoch;
        if (token && !keepsSequence(token, h.reconnectToken, changedEpoch)) {
          reconnectAttempt = 0n;
          session.resetSequence();
        }
        if (connected && changedEpoch) resetAtBaseline = true;
        session.beginStream(changedEpoch);
        session.tickRate = h.tickRate;
        epoch = h.streamEpoch;
        token = h.reconnectToken;
        accepted = true;
        continue;
      }
      if (!accepted) throw new Error("Expected a server hello");
      if (kind.case === "goodbye") {
        const { reason, message } = kind.value;
        const why = message || GoodbyeReason[reason] || "Session ended";
        if ([GoodbyeReason.LAGGED, GoodbyeReason.STALLED, GoodbyeReason.STOPPING].includes(reason))
          throw new ConnectError(why, Code.Unavailable);
        throw new Error(why);
      }
      if (kind.case === "baseline") {
        session.baseline(kind.value);
        stream.signal.throwIfAborted();
        if (kind.value.more) continue;
        if (!live) {
          stream.clearDeadline();
          session.attach(send);
          liveSince = performance.now();
          replayed = session.oldestSequence;
          live = true;
          connected = true;
          ready();
          options.onStatus?.("connected");
        }
      } else session.frame(kind.value, (result) => session.reply(result));
      options.onFrame?.(kind.value.tick, kind.case === "tick" ? kind.value.reset : resetAtBaseline);
      resetAtBaseline = false;
    }
    throw new ConnectError("World stream ended", Code.Unavailable);
  }

  async function run() {
    while (!controller.signal.aborted) {
      attempt = streamAttempt(timeoutMs, session);
      try {
        await Promise.race([receive(attempt), attempt.aborted]);
      } catch (cause) {
        if (controller.signal.aborted) return;
        const error = attempt.signal.aborted ? attempt.signal.reason : cause;
        // A new baseline alone is not evidence of a healthy connection. Back
        // off if it immediately closes or the same command still lacks a reply.
        if (liveSince !== undefined && performance.now() - liveSince >= 1000 &&
            (replayed === undefined || replayed !== session.oldestSequence)) failures = 0;
        if (!connected || !options.reconnect || !retryable(error) || failures >= 6) throw error;
      } finally {
        session.detach();
        attempt.abort();
      }
      if (controller.signal.aborted) return;
      if (liveSince !== undefined) options.onStatus?.("reconnecting");
      liveSince = undefined;
      if (controller.signal.aborted) return;
      if (failures > 0) await pause(250 * 2 ** (failures - 1), controller.signal);
      failures++;
    }
  }
  run().catch(stop);
  await initial;
  return {
    ...game,
    ordered: session.ordered.bind(session),
    control<State extends object, Marker, Input>(options: ControlOptions<State, Marker, Input>) {
      return control(session, options);
    },
    clock: session.networkClock,
    get pendingCommands() { return session.pendingCommands; },
    get tick() {
      return session.tick ?? 0n;
    },
    get tickRate() {
      return session.tickRate;
    },
    close,
    closed,
  };
}

export { Prediction } from "./prediction.js";
export { InputStream, type InputFrame, type InputOptions } from "./input.js";
export { MotionBuffer } from "./motion.js";
