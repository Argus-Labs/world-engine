import { SessionClock, type NetworkClock } from "./clock.js";
import { control, type ControlDriver, type ControlOptions } from "./control.js";
import { inflateRaw } from "./deflate.js";
import type { Sample } from "./motion.js";
import { MsgPackReader, MsgPackWriter } from "./msgpack.js";
import { WebSocketTransport, type Transport } from "./transport.js";

// -----------------------------------------------------------------------------
// Slim v4 Wire Constants (matching world/sync/wire.go & world/session/end.go)
// -----------------------------------------------------------------------------

/** Client-to-server frame kinds. */
export const CLIENT_FRAME_HELLO = 1;
export const CLIENT_FRAME_COMMAND_BATCH = 2;

/** Server-to-client frame kinds. */
export const SERVER_FRAME_HELLO = 1;
export const SERVER_FRAME_BASELINE = 2;
export const SERVER_FRAME_TICK = 3;
export const SERVER_FRAME_GOODBYE = 4;
export const SERVER_FRAME_COMPRESSED_BASELINE = 5;

/** ServerHello outcome status codes. */
export const HELLO_OK = 1;
export const HELLO_UPDATE_REQUIRED = 2;
export const HELLO_UNAUTHORIZED = 3;
export const HELLO_REJECTED = 4;
export const HELLO_SERVER_OLDER = 5;

/** Goodbye reasons sent before server-initiated session close. */
export const GOODBYE_REPLACED = 1;
export const GOODBYE_FLOODED = 2;
export const GOODBYE_LAGGED = 3;
export const GOODBYE_STOPPING = 4;

/** Command reply codes inside a Tick frame's ownBlock. */
export const REPLY_OK = 0;
export const REPLY_REJECTED = 1;
export const REPLY_BAD_REQUEST = 2;
export const REPLY_UNHANDLED = 3;
export const REPLY_INTERNAL = 4;

/** WebSocket application close codes (RFC 6455 private range 4001–4008). */
export const CLOSE_REPLACED = 4001;
export const CLOSE_FLOODED = 4002;
export const CLOSE_UNAUTHORIZED = 4003;
export const CLOSE_UPDATE_REQUIRED = 4004;
export const CLOSE_LAGGED = 4005;
export const CLOSE_STOPPING = 4006;
export const CLOSE_SERVER_OLDER = 4007;
export const CLOSE_REJECTED = 4008;

const MAX_COMMAND_BATCH = 256;
const MAX_PENDING_COMMANDS = 128;
const DEFAULT_RECONNECT_DELAY_MS = 500;
const MAX_RECONNECT_DELAY_MS = 30_000;

// -----------------------------------------------------------------------------
// Public Types
// -----------------------------------------------------------------------------

/** Allowed key types for Slim v4 `SyncMap` stores. */
export type SyncKey = number | bigint | string;

/** Generated MessagePack encoder/decoder pair for a schema type. */
export type Codec<T> = {
  readonly read: (r: MsgPackReader) => T;
  readonly write: (w: MsgPackWriter, v: T) => void;
};

/** Schema identity emitted by `world gen` and sent in `ClientHello`. */
export type SchemaDescriptor = {
  readonly protocolVersion: number;
  readonly schemaHash: string;
  readonly schemaRevision: bigint;
  readonly acceptedHashes: readonly string[];
};

/** Connection options passed to `connect()` / {@link openShard}. */
export type ConnectOptions = {
  url: string;
  devPlayer?: string;
  authToken?: string | (() => Promise<string> | string);
  transport?: Transport;
  reconnect?: boolean;
  reconnectDelayMs?: number;
  signal?: AbortSignal;
  now?: () => number;
};

/** Lifecycle state of a {@link ShardSession}. */
export type SessionStatus = "connecting" | "connected" | "reconnecting" | "closed";

/** Classification of why a stream ended, mapped 1-to-1 with WS close codes 4001–4008. */
export type StreamEndKind =
  | "closed"
  | "unavailable"
  | "unauthorized"
  | "update_required"
  | "superseded"
  | "failed";

/** Structured description delivered to `onEnd` listeners and {@link SessionEndError}. */
export interface StreamEnd {
  readonly kind: StreamEndKind;
  readonly code: number;
  readonly message: string;
  readonly terminal: boolean;
}

/** Non-OK command reply classifications. */
export type CommandErrorCode = "rejected" | "bad_request" | "unhandled" | "internal";

/** Error rejecting a command promise when the shard replies with a non-OK code. */
export class CommandError extends Error {
  override readonly name = "CommandError";
  constructor(
    readonly code: CommandErrorCode,
    message: string,
  ) {
    super(message || code);
  }
}

/** Error rejecting `ready` or pending commands when a session ends. */
export class SessionEndError extends Error {
  override readonly name = "SessionEndError";
  constructor(readonly end: StreamEnd) {
    super(end.message || `Session ended (${end.kind}, code ${end.code})`);
  }
}

export type MapChangeKind = "insert" | "update" | "delete";

export type MapChangeHandler<K extends SyncKey, V> = (
  key: K,
  change: MapChangeKind,
  value: V | undefined,
) => void;

export type TableWatchHandler<K extends SyncKey> = (
  changed: ReadonlySet<K> | null,
  reset: boolean,
) => void;

/** Read-only insertion-ordered view over a replicated `SyncMap<K, V>`. */
export interface SyncMapView<K extends SyncKey, V> extends ReadonlyMap<K, V> {
  onChange(fn: MapChangeHandler<K, V>): () => void;
  watch(fn: TableWatchHandler<K>): () => void;
  first(): V | undefined;
  only(): V | undefined;
  sample(key?: K): Sample<V> | undefined;
  readonly tick: bigint;
  readonly elapsedTicks: number;
  readonly jitterTicks: number;
  readonly tickRate: number;
  readonly receivedAt: number;
}

/** Alias for entity-keyed `SyncMapView<bigint, T>`. */
export type TableView<T> = SyncMapView<bigint, T>;

/** Read-only view over a replicated `SyncVar<T>`. */
export interface SyncVarView<T> {
  get(): T | undefined;
  has(): boolean;
  onChange(fn: (value: T) => void): () => void;
}

/** Read-only view over a private per-player `SyncPlayer<T>`. */
export interface SyncPlayerView<T> {
  get(): T | undefined;
  has(): boolean;
  onChange(fn: (value: T | undefined) => void): () => void;
}

/** Subscription handle for a replicated `Event<T>`. */
export interface EventView<T> {
  on(fn: (value: T, tick: bigint) => void): () => void;
}

/** Function sending a typed command to the shard and settling on its server reply. */
export type CommandSender<T> = (body: T) => Promise<void>;

/** Registration surface passed to the `bind` callback of {@link openShard}. */
export interface SchemaBinder {
  map<K extends SyncKey, V>(
    typeId: number,
    name: string,
    keyCodec: Codec<K>,
    valCodec: Codec<V>,
  ): SyncMapView<K, V>;
  var<T>(typeId: number, name: string, valCodec: Codec<T>): SyncVarView<T>;
  playerVar<T>(typeId: number, name: string, valCodec: Codec<T>): SyncPlayerView<T>;
  command<T>(typeId: number, name: string, valCodec: Codec<T>): CommandSender<T>;
  event<T>(typeId: number, name: string, valCodec: Codec<T>): EventView<T>;
}

/** Merged handle returned synchronously by {@link openShard} and generated `connect()`. */
export type ShardHandle<Api extends object> = Api & {
  readonly session: ShardSession;
  readonly tick: bigint;
  readonly ready: Promise<void>;
  readonly status: SessionStatus;
  readonly tickRate: number;
  readonly clock: NetworkClock;
  readonly pendingCommands: number;
  onTick(fn: (tick: bigint, reset: boolean) => void): () => void;
  onBaseline(fn: (tick: bigint, reset: boolean) => void): () => void;
  onReset(fn: (tick: bigint) => void): () => void;
  onEnd(fn: (end: StreamEnd) => void): () => void;
  onStatus(fn: (status: SessionStatus) => void): () => void;
  control<State extends object, Marker, Input>(
    options: ControlOptions<State, Marker, Input>,
  ): ControlDriver<State, Input>;
  close(code?: number, reason?: string): void;
};

// -----------------------------------------------------------------------------
// Close-Code & Status Mapping Helpers
// -----------------------------------------------------------------------------

/** Maps an RFC 6455 WebSocket close code (including 4001–4008) onto {@link StreamEndKind}. */
export function streamEndOfCloseCode(code: number): StreamEndKind {
  switch (code) {
    case CLOSE_REPLACED:
      return "superseded";
    case CLOSE_FLOODED:
    case CLOSE_REJECTED:
      return "failed";
    case CLOSE_UNAUTHORIZED:
      return "unauthorized";
    case CLOSE_UPDATE_REQUIRED:
      return "update_required";
    case CLOSE_LAGGED:
    case CLOSE_STOPPING:
    case CLOSE_SERVER_OLDER:
    case 1001:
      return "unavailable";
    default:
      return "closed";
  }
}

/** Reports whether `kind` is permanent and must never auto-reconnect. */
export function isTerminalStreamEnd(kind: StreamEndKind): boolean {
  return kind === "update_required" || kind === "superseded" || kind === "failed";
}

function endOfHelloStatus(status: number, message: string): StreamEnd {
  switch (status) {
    case HELLO_UPDATE_REQUIRED:
      return { kind: "update_required", code: CLOSE_UPDATE_REQUIRED, message, terminal: true };
    case HELLO_UNAUTHORIZED:
      return { kind: "unauthorized", code: CLOSE_UNAUTHORIZED, message, terminal: false };
    case HELLO_SERVER_OLDER:
      return { kind: "unavailable", code: CLOSE_SERVER_OLDER, message, terminal: false };
    case HELLO_REJECTED:
    default:
      return { kind: "failed", code: CLOSE_REJECTED, message, terminal: true };
  }
}

function endOfGoodbye(reason: number, message: string): StreamEnd {
  switch (reason) {
    case GOODBYE_REPLACED:
      return { kind: "superseded", code: CLOSE_REPLACED, message, terminal: true };
    case GOODBYE_LAGGED:
      return { kind: "unavailable", code: CLOSE_LAGGED, message, terminal: false };
    case GOODBYE_STOPPING:
      return { kind: "unavailable", code: CLOSE_STOPPING, message, terminal: false };
    case GOODBYE_FLOODED:
    default:
      return { kind: "failed", code: CLOSE_FLOODED, message, terminal: true };
  }
}

function replyErrorCode(code: number): CommandErrorCode {
  switch (code) {
    case REPLY_REJECTED:
      return "rejected";
    case REPLY_BAD_REQUEST:
      return "bad_request";
    case REPLY_UNHANDLED:
      return "unhandled";
    case REPLY_INTERNAL:
    default:
      return "internal";
  }
}

// -----------------------------------------------------------------------------
// Internal Store Implementations
// -----------------------------------------------------------------------------

interface SessionClockSource {
  readonly tick: bigint;
  readonly tickRate: number;
  readonly receivedAt: number;
  readonly clock: NetworkClock;
  elapsedTicks(): number;
  alpha(): number;
}

type HistoryEntry<T> = { value?: T };

type MapBinding = {
  stageUpserts(sectionBytes: Uint8Array): () => void;
  stageDeletes(sectionBytes: Uint8Array): () => void;
  stageBaseline(sectionBytes: Uint8Array): (reset: boolean) => void;
  applyEmptyBaseline(reset: boolean): void;
  beginTick(reset: boolean): void;
  publish(reset: boolean): void;
};

class SyncMapStore<K extends SyncKey, V> extends Map<K, V> implements SyncMapView<K, V> {
  private readonly changeListeners = new Set<MapChangeHandler<K, V>>();
  private readonly watchListeners = new Set<TableWatchHandler<K>>();
  private readonly pendingChanges: Array<[K, MapChangeKind, V | undefined]> = [];
  private readonly changed = new Set<K>();
  private previous?: Map<K, HistoryEntry<V>>;
  private readonly recorded: HistoryEntry<V>[] = [];
  private replaced = false;

  constructor(private readonly source: SessionClockSource) {
    super();
  }

  get tick(): bigint {
    return this.source.tick;
  }

  get elapsedTicks(): number {
    return this.source.elapsedTicks();
  }

  get jitterTicks(): number {
    return this.source.clock.jitterTicks;
  }

  get tickRate(): number {
    return this.source.tickRate;
  }

  get receivedAt(): number {
    return this.source.receivedAt;
  }

  onChange(fn: MapChangeHandler<K, V>): () => void {
    this.changeListeners.add(fn);
    return () => {
      this.changeListeners.delete(fn);
    };
  }

  watch(fn: TableWatchHandler<K>): () => void {
    this.watchListeners.add(fn);
    return () => {
      this.watchListeners.delete(fn);
    };
  }

  first(): V | undefined {
    return this.values().next().value;
  }

  private singleKey(): K | undefined {
    if (this.size > 1) {
      throw new Error("Expected at most one row. Select a key instead.");
    }
    return this.keys().next().value;
  }

  only(): V | undefined {
    const key = this.singleKey();
    return key === undefined ? undefined : this.get(key);
  }

  sample(key?: K): Sample<V> | undefined {
    this.previous ??= new Map();
    const target = key === undefined ? this.singleKey() : key;
    if (target === undefined) return undefined;
    const current = this.get(target);
    if (current === undefined) return undefined;
    const previous = this.previous.get(target)?.value;
    return {
      previous: previous ?? current,
      current,
      alpha: previous === undefined ? 1 : this.source.alpha(),
    };
  }

  beginTick(reset: boolean): void {
    for (const entry of this.recorded) entry.value = undefined;
    this.recorded.length = 0;
    if (reset) {
      if (this.changeListeners.size > 0) {
        for (const key of this.keys()) {
          this.pendingChanges.push([key, "delete", undefined]);
        }
      }
      this.previous?.clear();
      this.clear();
      this.replaced = true;
    }
  }

  applyBaselineEntries(entries: ReadonlyArray<readonly [K, V]>, reset: boolean): void {
    for (const entry of this.recorded) entry.value = undefined;
    this.recorded.length = 0;
    this.previous?.clear();

    if (this.changeListeners.size > 0) {
      if (reset) {
        for (const key of this.keys()) {
          this.pendingChanges.push([key, "delete", undefined]);
        }
        for (const [key, value] of entries) {
          this.pendingChanges.push([key, "insert", value]);
        }
      } else {
        const nextKeys = new Set<K>();
        for (const [key] of entries) nextKeys.add(key);
        for (const key of this.keys()) {
          if (!nextKeys.has(key)) {
            this.pendingChanges.push([key, "delete", undefined]);
          }
        }
        for (const [key, value] of entries) {
          this.pendingChanges.push([key, this.has(key) ? "update" : "insert", value]);
        }
      }
    }

    this.clear();
    for (const [key, value] of entries) {
      this.set(key, value);
    }
    this.replaced = true;
  }

  put(key: K, value: V): void {
    this.remember(key);
    const existed = this.has(key);
    this.set(key, value);
    if (this.changeListeners.size > 0) {
      this.pendingChanges.push([key, existed ? "update" : "insert", value]);
    }
    if (!this.replaced && this.watchListeners.size > 0) {
      this.changed.add(key);
    }
  }

  remove(key: K): void {
    if (this.delete(key)) {
      if (this.changeListeners.size > 0) {
        this.pendingChanges.push([key, "delete", undefined]);
      }
      if (!this.replaced && this.watchListeners.size > 0) {
        this.changed.add(key);
      }
    }
    const entry = this.previous?.get(key);
    if (entry) {
      entry.value = undefined;
      this.previous?.delete(key);
    }
  }

  publish(reset: boolean): void {
    const changes = this.pendingChanges.splice(0);
    const replaced = this.replaced;
    const hasWatch = replaced || this.changed.size > 0 || reset;
    try {
      for (const [key, kind, value] of changes) {
        for (const fn of this.changeListeners) {
          try {
            fn(key, kind, value);
          } catch {
            // Isolate user listener exceptions so replication continues uninterrupted.
          }
        }
      }
      if (hasWatch) {
        const arg = replaced ? null : this.changed;
        for (const fn of this.watchListeners) {
          try {
            fn(arg, reset);
          } catch {
            // Isolate user watch exceptions so replication continues uninterrupted.
          }
        }
      }
    } finally {
      this.changed.clear();
      this.replaced = false;
    }
  }

  private remember(key: K): void {
    if (!this.previous) return;
    const old = this.get(key);
    if (old === undefined) return;
    let entry = this.previous.get(key);
    if (!entry) {
      entry = {};
      this.previous.set(key, entry);
    }
    if (entry.value !== undefined) return;
    entry.value = old;
    this.recorded.push(entry);
  }
}

type VarBinding = {
  stageValue(valueBytes: Uint8Array): () => void;
  clear(): void;
  publish(): void;
};

class SyncVarStore<T> implements SyncVarView<T> {
  private value?: T;
  private present = false;
  private dirty = false;
  private readonly listeners = new Set<(value: T) => void>();

  get(): T | undefined {
    return this.present ? this.value : undefined;
  }

  has(): boolean {
    return this.present;
  }

  onChange(fn: (value: T) => void): () => void {
    this.listeners.add(fn);
    return () => {
      this.listeners.delete(fn);
    };
  }

  setValue(v: T): void {
    this.value = v;
    this.present = true;
    this.dirty = true;
  }

  clear(): void {
    this.value = undefined;
    this.present = false;
    this.dirty = false;
  }

  publish(): void {
    if (!this.dirty || !this.present) return;
    this.dirty = false;
    const v = this.value as T;
    for (const fn of this.listeners) {
      try {
        fn(v);
      } catch {
        // Isolate user listener exceptions so replication continues uninterrupted.
      }
    }
  }
}

type PlayerVarBinding = {
  stageValue(valueBytes: Uint8Array): () => void;
  clearForBaseline(): void;
  clearForReset(): void;
  remove(): void;
  publish(): void;
};

class SyncPlayerStore<T> implements SyncPlayerView<T> {
  private value?: T;
  private present = false;
  private dirty = false;
  private readonly listeners = new Set<(value: T | undefined) => void>();

  get(): T | undefined {
    return this.present ? this.value : undefined;
  }

  has(): boolean {
    return this.present;
  }

  onChange(fn: (value: T | undefined) => void): () => void {
    this.listeners.add(fn);
    return () => {
      this.listeners.delete(fn);
    };
  }

  setValue(v: T): void {
    this.value = v;
    this.present = true;
    this.dirty = true;
  }

  remove(): void {
    if (this.present) {
      this.value = undefined;
      this.present = false;
      this.dirty = true;
    }
  }

  clearForBaseline(): void {
    this.remove();
  }

  clearForReset(): void {
    this.remove();
  }

  publish(): void {
    if (!this.dirty) return;
    this.dirty = false;
    const v = this.present ? this.value : undefined;
    for (const fn of this.listeners) {
      try {
        fn(v);
      } catch {
        // Isolate user listener exceptions so replication continues uninterrupted.
      }
    }
  }
}

type EventBinding = {
  decode(payloadBytes: Uint8Array): (tick: bigint) => void;
};

class EventStore<T> implements EventView<T> {
  private readonly listeners = new Set<(value: T, tick: bigint) => void>();

  on(fn: (value: T, tick: bigint) => void): () => void {
    this.listeners.add(fn);
    return () => {
      this.listeners.delete(fn);
    };
  }

  emit(value: T, tick: bigint): void {
    for (const fn of this.listeners) {
      try {
        fn(value, tick);
      } catch {
        // Isolate user listener exceptions so replication continues uninterrupted.
      }
    }
  }
}

// -----------------------------------------------------------------------------
// Wire Parsing Types & Helpers
// -----------------------------------------------------------------------------

interface QueuedCommand {
  readonly seq: bigint;
  readonly typeId: number;
  readonly payload: Uint8Array;
}

interface PendingCommand {
  readonly seq: bigint;
  readonly sentAt: number;
  readonly resolve: () => void;
  readonly reject: (err: Error) => void;
}

interface StagedEvent {
  readonly orderIdx: number;
  readonly dispatch: (tick: bigint) => void;
}

interface DecodedReply {
  readonly seq: bigint;
  readonly code: number;
  readonly message: string;
}

type InboundItem =
  | { readonly kind: "message"; readonly data: Uint8Array }
  | { readonly kind: "close"; readonly code: number; readonly reason: string };

function readSectionPairs(r: MsgPackReader): Array<{ typeId: number; bytes: Uint8Array }> {
  const count = r.readArrayHeader();
  const out: Array<{ typeId: number; bytes: Uint8Array }> = [];
  for (let i = 0; i < count; i++) {
    const pairLen = r.readArrayHeader();
    if (pairLen < 2) throw new Error("Malformed section pair");
    const typeId = r.readUint();
    const bytes = r.readBytesView();
    for (let j = 2; j < pairLen; j++) r.skip();
    out.push({ typeId, bytes });
  }
  return out;
}

function readRawEvents(
  r: MsgPackReader,
  bindings: ReadonlyMap<number, EventBinding>,
  dst: StagedEvent[],
): void {
  const count = r.readArrayHeader();
  for (let i = 0; i < count; i++) {
    const fields = r.readArrayHeader();
    if (fields < 3) throw new Error("Malformed event tuple");
    const orderIdx = r.readUint();
    const typeId = r.readUint();
    const payload = r.readBytesView();
    for (let j = 3; j < fields; j++) r.skip();
    const binding = bindings.get(typeId);
    if (binding) {
      dst.push({ orderIdx, dispatch: binding.decode(payload) });
    }
  }
}

function readReplies(r: MsgPackReader): DecodedReply[] {
  const count = r.readArrayHeader();
  const out: DecodedReply[] = [];
  for (let i = 0; i < count; i++) {
    const fields = r.readArrayHeader();
    if (fields < 3) throw new Error("Malformed reply tuple");
    const seq = r.readUint64();
    const code = r.readUint();
    const message = r.readString();
    for (let j = 3; j < fields; j++) r.skip();
    out.push({ seq, code, message });
  }
  return out;
}

// -----------------------------------------------------------------------------
// ShardSession
// -----------------------------------------------------------------------------

/**
 * Slim v4 shard client session managing the WebSocket lifecycle, schema handshake,
 * MessagePack Baseline/CompressedBaseline/Tick decoding, command batching, and reconnection.
 */
export class ShardSession implements SchemaBinder, SessionClockSource {
  private readonly transport: Transport;
  private readonly now: () => number;
  private readonly sessionClock: SessionClock;
  private readonly cmdWriter = new MsgPackWriter(512);

  private readonly mapBindings = new Map<number, MapBinding>();
  private readonly varBindings = new Map<number, VarBinding>();
  private readonly playerVarBindings = new Map<number, PlayerVarBinding>();
  private readonly eventBindings = new Map<number, EventBinding>();

  private readonly tickListeners = new Set<(tick: bigint, reset: boolean) => void>();
  private readonly baselineListeners = new Set<(tick: bigint, reset: boolean) => void>();
  private readonly resetListeners = new Set<(tick: bigint) => void>();
  private readonly endListeners = new Set<(end: StreamEnd) => void>();
  private readonly statusListeners = new Set<(status: SessionStatus) => void>();

  private _tick = 0n;
  private _tickRate = 0;
  private _status: SessionStatus = "connecting";
  private _sessionId = "";
  private _serverSchemaHash = "";
  private _serverSchemaRevision = 0n;
  private _baselineId = 0;
  private _worldId = 0;

  private frameTime = 0;
  private attemptId = 0;
  private helloAccepted = false;
  private baselineReceived = false;
  private closed = false;
  private started = false;
  private failures = 0;
  private reconnectTimer?: ReturnType<typeof setTimeout>;
  private lastTransportError?: string;

  private inboundQueue: InboundItem[] = [];
  private drainingInbound = false;

  private nextSeq = 1n;
  private readonly pending = new Map<bigint, PendingCommand>();
  private readonly sendQueue: QueuedCommand[] = [];
  private flushing = false;

  private readySettled = false;
  private readyResolve!: () => void;
  private readyReject!: (err: Error) => void;
  readonly ready: Promise<void>;

  private readonly abortListener?: () => void;

  constructor(
    private readonly options: ConnectOptions,
    private readonly schema: SchemaDescriptor,
  ) {
    this.transport = options.transport ?? new WebSocketTransport();
    this.now = options.now ?? (() => performance.now());
    this.sessionClock = new SessionClock(this.now);

    this.ready = new Promise<void>((resolve, reject) => {
      this.readyResolve = resolve;
      this.readyReject = reject;
    });
    // Mark the promise handled so callers relying exclusively on `onEnd` do not trigger
    // UnhandledPromiseRejection, while `await session.ready` still rejects with the error.
    this.ready.catch(() => {});

    if (options.signal) {
      if (options.signal.aborted) {
        this.closed = true;
        this._status = "closed";
        this.settleReadyError(new Error("Connection aborted"));
      } else {
        this.abortListener = () => this.close();
        options.signal.addEventListener("abort", this.abortListener, { once: true });
      }
    }
  }

  get tick(): bigint {
    return this._tick;
  }

  get tickRate(): number {
    return this._tickRate;
  }

  get status(): SessionStatus {
    return this._status;
  }

  get sessionId(): string {
    return this._sessionId;
  }

  get serverSchemaHash(): string {
    return this._serverSchemaHash;
  }

  get serverSchemaRevision(): bigint {
    return this._serverSchemaRevision;
  }

  get clock(): NetworkClock {
    return this.sessionClock;
  }

  get pendingCommands(): number {
    return this.pending.size;
  }

  get online(): boolean {
    return this._status === "connected";
  }

  get uploading(): boolean {
    return this.flushing;
  }

  get baselineId(): number {
    return this._baselineId;
  }

  get worldId(): number {
    return this._worldId;
  }

  /** Local monotonic seconds when the latest baseline or tick frame arrived. */
  get receivedAt(): number {
    return this.frameTime / 1000;
  }

  elapsedTicks(): number {
    return Math.max(0, ((this.now() - this.frameTime) * this._tickRate) / 1000);
  }

  alpha(): number {
    return this._tickRate > 0 ? Math.min(1, this.elapsedTicks()) : 1;
  }

  // ---------------------------------------------------------------------------
  // SchemaBinder Implementation
  // ---------------------------------------------------------------------------

  map<K extends SyncKey, V>(
    typeId: number,
    _name: string,
    keyCodec: Codec<K>,
    valCodec: Codec<V>,
  ): SyncMapView<K, V> {
    const store = new SyncMapStore<K, V>(this);
    const decodeRows = (sectionBytes: Uint8Array): Array<readonly [K, V]> => {
      const sr = new MsgPackReader(sectionBytes);
      const count = sr.readArrayHeader();
      const rows: Array<readonly [K, V]> = [];
      for (let i = 0; i < count; i++) {
        const pairLen = sr.readArrayHeader();
        if (pairLen < 2) throw new Error("Malformed map row pair");
        const key = keyCodec.read(sr);
        const val = valCodec.read(sr);
        for (let j = 2; j < pairLen; j++) sr.skip();
        rows.push([key, val]);
      }
      return rows;
    };

    this.mapBindings.set(typeId, {
      stageUpserts: (sectionBytes) => {
        const rows = decodeRows(sectionBytes);
        return () => {
          for (const [k, v] of rows) store.put(k, v);
        };
      },
      stageDeletes: (sectionBytes) => {
        const sr = new MsgPackReader(sectionBytes);
        const count = sr.readArrayHeader();
        const keys: K[] = [];
        for (let i = 0; i < count; i++) keys.push(keyCodec.read(sr));
        return () => {
          for (const k of keys) store.remove(k);
        };
      },
      stageBaseline: (sectionBytes) => {
        const rows = decodeRows(sectionBytes);
        return (reset) => {
          store.applyBaselineEntries(rows, reset);
        };
      },
      applyEmptyBaseline: (reset) => {
        store.applyBaselineEntries([], reset);
      },
      beginTick: (reset) => {
        store.beginTick(reset);
      },
      publish: (reset) => {
        store.publish(reset);
      },
    });
    return store;
  }

  var<T>(typeId: number, _name: string, valCodec: Codec<T>): SyncVarView<T> {
    const store = new SyncVarStore<T>();
    this.varBindings.set(typeId, {
      stageValue: (valueBytes) => {
        const val = valCodec.read(new MsgPackReader(valueBytes));
        return () => {
          store.setValue(val);
        };
      },
      clear: () => {
        store.clear();
      },
      publish: () => {
        store.publish();
      },
    });
    return store;
  }

  playerVar<T>(typeId: number, _name: string, valCodec: Codec<T>): SyncPlayerView<T> {
    const store = new SyncPlayerStore<T>();
    this.playerVarBindings.set(typeId, {
      stageValue: (valueBytes) => {
        const val = valCodec.read(new MsgPackReader(valueBytes));
        return () => {
          store.setValue(val);
        };
      },
      clearForBaseline: () => {
        store.clearForBaseline();
      },
      clearForReset: () => {
        store.clearForReset();
      },
      remove: () => {
        store.remove();
      },
      publish: () => {
        store.publish();
      },
    });
    return store;
  }

  command<T>(typeId: number, _name: string, valCodec: Codec<T>): CommandSender<T> {
    return (body: T): Promise<void> => {
      if (this.closed) {
        return Promise.reject(new Error("Session is closed"));
      }
      if (this._status !== "connected") {
        return Promise.reject(new Error("Session is not connected"));
      }
      if (this.pending.size >= MAX_PENDING_COMMANDS) {
        return Promise.reject(new Error("Too many pending commands"));
      }

      let payload: Uint8Array;
      try {
        const w = new MsgPackWriter();
        valCodec.write(w, body);
        payload = w.toUint8Array();
      } catch (err) {
        return Promise.reject(err instanceof Error ? err : new Error(String(err)));
      }

      const seq = this.nextSeq++;
      return new Promise<void>((resolve, reject) => {
        this.pending.set(seq, { seq, sentAt: this.now(), resolve, reject });
        this.sendQueue.push({ seq, typeId, payload });
        this.scheduleCommandFlush();
      });
    };
  }

  event<T>(typeId: number, _name: string, valCodec: Codec<T>): EventView<T> {
    const store = new EventStore<T>();
    this.eventBindings.set(typeId, {
      decode: (payloadBytes) => {
        const val = valCodec.read(new MsgPackReader(payloadBytes));
        return (tick) => {
          store.emit(val, tick);
        };
      },
    });
    return store;
  }

  // ---------------------------------------------------------------------------
  // Lifecycle Listeners
  // ---------------------------------------------------------------------------

  onTick(fn: (tick: bigint, reset: boolean) => void): () => void {
    this.tickListeners.add(fn);
    return () => {
      this.tickListeners.delete(fn);
    };
  }

  onBaseline(fn: (tick: bigint, reset: boolean) => void): () => void {
    this.baselineListeners.add(fn);
    return () => {
      this.baselineListeners.delete(fn);
    };
  }

  onReset(fn: (tick: bigint) => void): () => void {
    this.resetListeners.add(fn);
    return () => {
      this.resetListeners.delete(fn);
    };
  }

  onEnd(fn: (end: StreamEnd) => void): () => void {
    this.endListeners.add(fn);
    return () => {
      this.endListeners.delete(fn);
    };
  }

  onStatus(fn: (status: SessionStatus) => void): () => void {
    this.statusListeners.add(fn);
    return () => {
      this.statusListeners.delete(fn);
    };
  }

  // ---------------------------------------------------------------------------
  // Connection Lifecycle
  // ---------------------------------------------------------------------------

  /** Opens the initial transport connection. Idempotent. */
  start(): void {
    if (this.started || this.closed) return;
    this.started = true;
    this.connectAttempt();
  }

  /** Cleanly closes the session, cancels reconnection, and rejects pending commands. */
  close(code = 1000, reason = ""): void {
    if (this.closed) return;
    this.closed = true;
    this.attemptId++;
    this.clearReconnectTimer();
    if (this.abortListener && this.options.signal) {
      this.options.signal.removeEventListener("abort", this.abortListener);
    }
    this.inboundQueue.length = 0;
    this.drainingInbound = false;
    this.sendQueue.length = 0;
    this.flushing = false;
    const closeErr = new Error(reason || "Session closed");
    this.rejectPendingCommands(closeErr);
    this.settleReadyError(closeErr);
    try {
      this.transport.close(code, reason);
    } catch {
      // Ignore transport close errors during shutdown.
    }
    this.setStatus("closed");
  }

  private connectAttempt(): void {
    if (this.closed) return;
    this.clearReconnectTimer();
    const attempt = ++this.attemptId;
    this.helloAccepted = false;
    this.baselineReceived = false;
    this.lastTransportError = undefined;
    this.inboundQueue = [];
    this.drainingInbound = false;
    this.nextSeq = 1n;
    this.sendQueue.length = 0;
    this.flushing = false;

    try {
      this.transport.connect(this.options.url, {
        onOpen: () => {
          if (attempt !== this.attemptId || this.closed) return;
          this.handleOpen(attempt);
        },
        onMessage: (data) => {
          if (attempt !== this.attemptId || this.closed) return;
          this.enqueueInbound(attempt, { kind: "message", data });
        },
        onClose: (code, reason) => {
          if (attempt !== this.attemptId || this.closed) return;
          this.enqueueInbound(attempt, { kind: "close", code, reason });
        },
        onError: (err) => {
          if (attempt !== this.attemptId || this.closed) return;
          this.lastTransportError = err instanceof Error ? err.message : "transport error";
        },
      });
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      this.endAttempt(attempt, { kind: "failed", code: 1006, message, terminal: true });
    }
  }

  private handleOpen(attempt: number): void {
    const tokenSource = this.options.authToken;
    if (typeof tokenSource === "function") {
      let result: string | Promise<string>;
      try {
        result = tokenSource();
      } catch (err) {
        const message = err instanceof Error ? err.message : String(err);
        this.endAttempt(attempt, {
          kind: "unauthorized",
          code: CLOSE_UNAUTHORIZED,
          message,
          terminal: false,
        });
        return;
      }
      if (typeof result === "string") {
        this.sendClientHello(attempt, result);
      } else {
        void result.then(
          (token) => {
            if (attempt !== this.attemptId || this.closed) return;
            this.sendClientHello(attempt, token);
          },
          (err: unknown) => {
            if (attempt !== this.attemptId || this.closed) return;
            const message = err instanceof Error ? err.message : String(err);
            this.endAttempt(attempt, {
              kind: "unauthorized",
              code: CLOSE_UNAUTHORIZED,
              message,
              terminal: false,
            });
          },
        );
      }
      return;
    }

    this.sendClientHello(attempt, tokenSource ?? "");
  }

  private sendClientHello(attempt: number, authToken: string): void {
    if (attempt !== this.attemptId || this.closed) return;
    const w = new MsgPackWriter(128);
    w.writeArrayHeader(2);
    w.writeUint(CLIENT_FRAME_HELLO);
    w.writeArrayHeader(6);
    w.writeUint(this.schema.protocolVersion);
    w.writeString(this.schema.schemaHash);
    w.writeUint64(this.schema.schemaRevision);
    w.writeArrayHeader(this.schema.acceptedHashes.length);
    for (const hash of this.schema.acceptedHashes) {
      w.writeString(hash);
    }
    w.writeString(authToken);
    w.writeString(this.options.devPlayer ?? "");

    try {
      this.transport.send(w.toUint8Array());
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      this.endAttempt(attempt, { kind: "closed", code: 1006, message, terminal: false });
    }
  }

  // ---------------------------------------------------------------------------
  // Ordered Inbound Processing (preserves strict order across async inflateRaw)
  // ---------------------------------------------------------------------------

  private enqueueInbound(attempt: number, item: InboundItem): void {
    this.inboundQueue.push(item);
    if (!this.drainingInbound) {
      void this.drainInbound(attempt);
    }
  }

  private async drainInbound(attempt: number): Promise<void> {
    this.drainingInbound = true;
    try {
      while (this.inboundQueue.length > 0 && attempt === this.attemptId && !this.closed) {
        const item = this.inboundQueue.shift()!;
        if (item.kind === "close") {
          const kind = streamEndOfCloseCode(item.code);
          const message = item.reason || this.lastTransportError || "";
          this.endAttempt(attempt, {
            kind,
            code: item.code,
            message,
            terminal: isTerminalStreamEnd(kind),
          });
          return;
        }
        await this.handleFrame(item.data, attempt);
      }
    } catch (err) {
      if (attempt !== this.attemptId || this.closed) return;
      const message = err instanceof Error ? err.message : String(err);
      this.endAttempt(attempt, { kind: "failed", code: 1002, message, terminal: true });
    } finally {
      if (attempt === this.attemptId) {
        this.drainingInbound = false;
      }
    }
  }

  private async handleFrame(raw: Uint8Array, attempt: number): Promise<void> {
    const r = new MsgPackReader(raw);
    const envelopeLen = r.readArrayHeader();
    if (envelopeLen < 2) {
      throw new Error(`Malformed server frame envelope length ${envelopeLen}`);
    }
    const kind = r.readUint();

    switch (kind) {
      case SERVER_FRAME_HELLO:
        this.handleServerHello(r, attempt);
        for (let i = 2; i < envelopeLen; i++) r.skip();
        return;

      case SERVER_FRAME_BASELINE:
        if (!this.helloAccepted) throw new Error("Received Baseline before ServerHello");
        this.applyBaselineBody(r);
        for (let i = 2; i < envelopeLen; i++) r.skip();
        return;

      case SERVER_FRAME_COMPRESSED_BASELINE: {
        if (!this.helloAccepted) throw new Error("Received CompressedBaseline before ServerHello");
        const fields = r.readArrayHeader();
        if (fields < 1) throw new Error("Malformed CompressedBaseline body");
        const compressed = r.readBytesView();
        for (let i = 1; i < fields; i++) r.skip();
        for (let i = 2; i < envelopeLen; i++) r.skip();
        const plain = await inflateRaw(compressed);
        if (attempt !== this.attemptId || this.closed) return;
        this.applyBaselineBody(new MsgPackReader(plain));
        return;
      }

      case SERVER_FRAME_TICK:
        if (!this.helloAccepted || !this.baselineReceived) {
          throw new Error("Received Tick before initial Baseline");
        }
        this.applyTickBody(r);
        for (let i = 2; i < envelopeLen; i++) r.skip();
        return;

      case SERVER_FRAME_GOODBYE:
        this.handleGoodbye(r, attempt);
        for (let i = 2; i < envelopeLen; i++) r.skip();
        return;

      default:
        // Forward-compatible: skip unknown server frame kinds cleanly instead of terminating.
        for (let i = 1; i < envelopeLen; i++) r.skip();
        return;
    }
  }

  private handleServerHello(r: MsgPackReader, attempt: number): void {
    const fields = r.readArrayHeader();
    if (fields < 6) throw new Error("Malformed ServerHello body");
    const status = r.readUint();
    const serverHash = r.readString();
    const serverRevision = r.readUint64();
    const tickRateHz = r.readUint();
    const sessionId = r.readString();
    const message = r.readString();
    for (let i = 6; i < fields; i++) r.skip();

    this._serverSchemaHash = serverHash;
    this._serverSchemaRevision = serverRevision;

    if (status !== HELLO_OK) {
      this.endAttempt(attempt, endOfHelloStatus(status, message));
      return;
    }

    if (this.helloAccepted) {
      throw new Error("Duplicate ServerHello");
    }

    this.helloAccepted = true;
    this._tickRate = tickRateHz;
    this._sessionId = sessionId;
  }

  private handleGoodbye(r: MsgPackReader, attempt: number): void {
    const fields = r.readArrayHeader();
    if (fields < 2) throw new Error("Malformed Goodbye body");
    const reason = r.readUint();
    const message = r.readString();
    for (let i = 2; i < fields; i++) r.skip();
    this.endAttempt(attempt, endOfGoodbye(reason, message));
  }

  private applyBaselineBody(r: MsgPackReader): void {
    const fields = r.readArrayHeader();
    if (fields < 5) throw new Error("Malformed Baseline body");
    const tick = r.readUint64();
    const reset = r.readBool();
    const mapSections = readSectionPairs(r);
    const varSections = readSectionPairs(r);
    const playerSections = readSectionPairs(r);
    for (let i = 5; i < fields; i++) r.skip();

    // Stage all decodes before mutating visible state.
    const stagedMaps = new Map<number, (reset: boolean) => void>();
    for (const sec of mapSections) {
      const binding = this.mapBindings.get(sec.typeId);
      if (binding) stagedMaps.set(sec.typeId, binding.stageBaseline(sec.bytes));
    }

    const stagedVars = new Map<number, () => void>();
    for (const sec of varSections) {
      const binding = this.varBindings.get(sec.typeId);
      if (binding) stagedVars.set(sec.typeId, binding.stageValue(sec.bytes));
    }

    const stagedPlayers = new Map<number, () => void>();
    for (const sec of playerSections) {
      const binding = this.playerVarBindings.get(sec.typeId);
      if (binding) stagedPlayers.set(sec.typeId, binding.stageValue(sec.bytes));
    }

    // Commit atomically.
    this.frameTime = this.now();
    this._tick = tick;
    this.baselineReceived = true;
    this._baselineId++;
    if (reset) this._worldId++;
    this.failures = 0;
    this.sessionClock.baseline(tick, this._tickRate);

    for (const [typeId, binding] of this.mapBindings) {
      const apply = stagedMaps.get(typeId);
      if (apply) apply(reset);
      else binding.applyEmptyBaseline(reset);
    }

    for (const [typeId, binding] of this.varBindings) {
      const apply = stagedVars.get(typeId);
      if (apply) apply();
      else binding.clear();
    }

    for (const [typeId, binding] of this.playerVarBindings) {
      const apply = stagedPlayers.get(typeId);
      if (apply) apply();
      else binding.clearForBaseline();
    }

    this.setStatus("connected");
    this.settleReadyOk();

    // Notify listeners after all state has committed.
    if (reset) {
      for (const fn of this.resetListeners) fn(tick);
    }
    for (const binding of this.mapBindings.values()) binding.publish(reset);
    for (const binding of this.varBindings.values()) binding.publish();
    for (const binding of this.playerVarBindings.values()) binding.publish();
    for (const fn of this.baselineListeners) {
      try {
        fn(tick, reset);
      } catch {
        // Isolate user listener exceptions.
      }
    }
  }

  private applyTickBody(r: MsgPackReader): void {
    const fields = r.readArrayHeader();
    if (fields < 4) throw new Error("Malformed Tick body");
    const tick = r.readUint64();
    const reset = r.readBool();
    const sharedBytes = r.readBytesView();
    const ownBytes = r.readBytesView();
    for (let i = 4; i < fields; i++) r.skip();

    // Stage sharedBlock and ownBlock completely before mutating state.
    const mapUpsertApplies: Array<() => void> = [];
    const mapDeleteApplies: Array<() => void> = [];
    const varApplies: Array<() => void> = [];
    const playerUpsertApplies: Array<() => void> = [];
    const playerDeletes: number[] = [];
    const events: StagedEvent[] = [];
    let replies: DecodedReply[] = [];

    if (sharedBytes.byteLength > 0) {
      const sr = new MsgPackReader(sharedBytes);
      const sf = sr.readArrayHeader();
      if (sf < 4) throw new Error("Malformed sharedBlock");

      for (const sec of readSectionPairs(sr)) {
        const binding = this.mapBindings.get(sec.typeId);
        if (binding) mapUpsertApplies.push(binding.stageUpserts(sec.bytes));
      }
      for (const sec of readSectionPairs(sr)) {
        const binding = this.mapBindings.get(sec.typeId);
        if (binding) mapDeleteApplies.push(binding.stageDeletes(sec.bytes));
      }
      for (const sec of readSectionPairs(sr)) {
        const binding = this.varBindings.get(sec.typeId);
        if (binding) varApplies.push(binding.stageValue(sec.bytes));
      }
      readRawEvents(sr, this.eventBindings, events);
      for (let i = 4; i < sf; i++) sr.skip();
    }

    if (ownBytes.byteLength > 0) {
      const or = new MsgPackReader(ownBytes);
      const of = or.readArrayHeader();
      if (of < 4) throw new Error("Malformed ownBlock");

      for (const sec of readSectionPairs(or)) {
        const binding = this.playerVarBindings.get(sec.typeId);
        if (binding) playerUpsertApplies.push(binding.stageValue(sec.bytes));
      }
      const delCount = or.readArrayHeader();
      for (let i = 0; i < delCount; i++) {
        playerDeletes.push(or.readUint());
      }
      readRawEvents(or, this.eventBindings, events);
      replies = readReplies(or);
      for (let i = 4; i < of; i++) or.skip();
    }

    // Merge broadcastEvents and toEvents in strict ascending orderIdx order.
    if (events.length > 1) {
      events.sort((a, b) => a.orderIdx - b.orderIdx);
    }

    // Commit atomically.
    this.frameTime = this.now();
    this._tick = tick;
    if (reset) {
      this._worldId++;
      this.sessionClock.baseline(tick, this._tickRate);
    } else {
      this.sessionClock.frame(tick);
    }

    for (const binding of this.mapBindings.values()) binding.beginTick(reset);
    if (reset) {
      for (const binding of this.varBindings.values()) binding.clear();
      for (const binding of this.playerVarBindings.values()) binding.clearForReset();
    }

    for (const apply of mapUpsertApplies) apply();
    for (const apply of mapDeleteApplies) apply();
    for (const apply of varApplies) apply();
    for (const apply of playerUpsertApplies) apply();
    for (const typeId of playerDeletes) {
      this.playerVarBindings.get(typeId)?.remove();
    }

    // Publish notifications, ordered events, replies, and tick hook.
    if (reset) {
      for (const fn of this.resetListeners) {
        try {
          fn(tick);
        } catch {
          // Isolate user listener exceptions so replication continues uninterrupted.
        }
      }
    }
    for (const binding of this.mapBindings.values()) binding.publish(reset);
    for (const binding of this.varBindings.values()) binding.publish();
    for (const binding of this.playerVarBindings.values()) binding.publish();

    for (const ev of events) {
      ev.dispatch(tick);
    }

    for (const rep of replies) {
      this.settleReply(rep);
    }

    for (const fn of this.tickListeners) {
      try {
        fn(tick, reset);
      } catch {
        // Isolate user listener exceptions so replication continues uninterrupted.
      }
    }
  }

  // ---------------------------------------------------------------------------
  // Command Batching & Reply Settlement
  // ---------------------------------------------------------------------------

  private scheduleCommandFlush(): void {
    if (this.flushing || this.sendQueue.length === 0 || this._status !== "connected") return;
    this.flushing = true;
    const attempt = this.attemptId;
    queueMicrotask(() => {
      if (attempt !== this.attemptId || this.closed) {
        if (attempt === this.attemptId) this.flushing = false;
        return;
      }
      try {
        while (this.sendQueue.length > 0 && attempt === this.attemptId && this._status === "connected") {
          const batch = this.sendQueue.splice(0, MAX_COMMAND_BATCH);
          this.cmdWriter.reset();
          this.cmdWriter.writeArrayHeader(2);
          this.cmdWriter.writeUint(CLIENT_FRAME_COMMAND_BATCH);
          this.cmdWriter.writeArrayHeader(batch.length);
          for (const cmd of batch) {
            this.cmdWriter.writeArrayHeader(3);
            this.cmdWriter.writeUint64(cmd.seq);
            this.cmdWriter.writeUint(cmd.typeId);
            this.cmdWriter.writeBytes(cmd.payload);
          }
          this.transport.send(this.cmdWriter.toUint8Array());
        }
      } catch (err) {
        const message = err instanceof Error ? err.message : String(err);
        this.endAttempt(attempt, { kind: "closed", code: 1006, message, terminal: false });
      } finally {
        if (attempt === this.attemptId) {
          this.flushing = false;
        }
      }
    });
  }

  private settleReply(rep: DecodedReply): void {
    const pending = this.pending.get(rep.seq);
    if (!pending) return;
    this.pending.delete(rep.seq);
    this.sessionClock.reply(pending.sentAt);
    if (rep.code === REPLY_OK) {
      pending.resolve();
    } else {
      pending.reject(new CommandError(replyErrorCode(rep.code), rep.message));
    }
  }

  // ---------------------------------------------------------------------------
  // End / Reconnect State Machine
  // ---------------------------------------------------------------------------

  private canReconnect(end: StreamEnd): boolean {
    if (this.closed || !this.options.reconnect) return false;
    if (end.terminal || isTerminalStreamEnd(end.kind)) return false;
    if (end.kind === "unauthorized") {
      return typeof this.options.authToken === "function";
    }
    return end.kind === "closed" || end.kind === "unavailable";
  }

  private endAttempt(attempt: number, end: StreamEnd): void {
    if (attempt !== this.attemptId || this.closed) return;
    // Invalidate this attempt immediately so any follow-up WS onClose for the same socket is ignored.
    this.attemptId++;
    this.inboundQueue.length = 0;
    this.drainingInbound = false;
    this.sendQueue.length = 0;
    this.flushing = false;
    this.helloAccepted = false;
    this.baselineReceived = false;

    try {
      this.transport.close();
    } catch {
      // Ignore close errors while tearing down a finished attempt.
    }

    const err = new SessionEndError(end);
    this.rejectPendingCommands(err);

    const willReconnect = this.canReconnect(end);
    if (!willReconnect) {
      this.closed = true;
      if (this.abortListener && this.options.signal) {
        this.options.signal.removeEventListener("abort", this.abortListener);
      }
      this.settleReadyError(err);
      this.setStatus("closed");
      for (const fn of this.endListeners) {
        try {
          fn(end);
        } catch {
          // Isolate user listener exceptions.
        }
      }
      return;
    }

    this.setStatus("reconnecting");
    for (const fn of this.endListeners) {
      try {
        fn(end);
      } catch {
        // Isolate user listener exceptions.
      }
    }
    // An `onEnd` listener may have called `close()`.
    if (this.closed) return;

    const baseDelay = this.options.reconnectDelayMs ?? DEFAULT_RECONNECT_DELAY_MS;
    const delay = Math.min(
      Math.max(baseDelay, MAX_RECONNECT_DELAY_MS),
      baseDelay * 2 ** Math.min(this.failures, 6),
    );
    this.failures++;

    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = undefined;
      if (!this.closed) this.connectAttempt();
    }, Math.max(0, delay));
  }

  private rejectPendingCommands(err: Error): void {
    for (const pending of this.pending.values()) {
      pending.reject(err);
    }
    this.pending.clear();
  }

  private setStatus(next: SessionStatus): void {
    if (this._status === next) return;
    this._status = next;
    for (const fn of this.statusListeners) {
      try {
        fn(next);
      } catch {
        // Isolate user listener exceptions.
      }
    }
  }

  private settleReadyOk(): void {
    if (this.readySettled) return;
    this.readySettled = true;
    this.readyResolve();
  }

  private settleReadyError(err: Error): void {
    if (this.readySettled) return;
    this.readySettled = true;
    this.readyReject(err);
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== undefined) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = undefined;
    }
  }
}

// -----------------------------------------------------------------------------
// Entrypoint Consumed by Generated `game.gen.ts`
// -----------------------------------------------------------------------------

/**
 * Opens a Slim v4 shard session, binds schema views/commands/events via `bind`,
 * initiates the connection, and returns the combined shard handle synchronously.
 */
export function openShard<Api extends object>(
  options: ConnectOptions,
  schema: SchemaDescriptor,
  bind: (binder: SchemaBinder) => Api,
): ShardHandle<Api> {
  const session = new ShardSession(options, schema);
  const api = bind(session);
  session.start();

  return {
    ...api,
    session,
    get tick() {
      return session.tick;
    },
    get ready() {
      return session.ready;
    },
    get status() {
      return session.status;
    },
    get tickRate() {
      return session.tickRate;
    },
    get clock() {
      return session.clock;
    },
    get pendingCommands() {
      return session.pendingCommands;
    },
    onTick: (fn) => session.onTick(fn),
    onBaseline: (fn) => session.onBaseline(fn),
    onReset: (fn) => session.onReset(fn),
    onEnd: (fn) => session.onEnd(fn),
    onStatus: (fn) => session.onStatus(fn),
    control: <State extends object, Marker, Input>(
      controlOptions: ControlOptions<State, Marker, Input>,
    ) => control(session, controlOptions),
    close: (code?: number, reason?: string) => session.close(code, reason),
  };
}
