// Verify the published npm tarball has zero runtime dependencies and works
// cleanly when installed in an isolated consumer project outside the workspace.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const consumer = mkdtempSync(join(tmpdir(), "world-sdk-consumer-"));
function npm(cwd, ...args) {
  execFileSync(process.execPath, [process.env.npm_execpath, ...args], { cwd, stdio: "inherit" });
}

try {
  const sdk = JSON.parse(readFileSync("package.json", "utf8"));
  assert.equal(sdk.dependencies, undefined, "SDK must have zero runtime dependencies");

  const tgz = `argus-labs-world-${sdk.version}.tgz`;
  npm(process.cwd(), "pack", "--pack-destination", consumer);

  writeFileSync(
    join(consumer, "package.json"),
    JSON.stringify({
      name: "world-sdk-consumer-check",
      private: true,
      type: "module",
      dependencies: {
        [sdk.name]: `file:${tgz}`,
      },
      devDependencies: {
        "@types/node": sdk.devDependencies["@types/node"],
        "@types/three": sdk.devDependencies["@types/three"],
        three: sdk.devDependencies.three,
        typescript: sdk.devDependencies.typescript,
      },
      scripts: {
        build: "tsc",
      },
    }),
  );

  writeFileSync(
    join(consumer, "tsconfig.json"),
    JSON.stringify({
      compilerOptions: {
        strict: true,
        target: "ES2022",
        module: "ESNext",
        moduleResolution: "Bundler",
        outDir: "dist",
        skipLibCheck: true,
      },
      include: ["check.ts"],
    }),
  );

  writeFileSync(
    join(consumer, "check.ts"),
    `import assert from "node:assert/strict";
import { deflateRawSync } from "node:zlib";
import { Group, Scene } from "three";
import {
  FixedStepClock,
  HELLO_OK,
  InputStream,
  MotionBuffer,
  MsgPackReader,
  MsgPackWriter,
  Prediction,
  SERVER_FRAME_COMPRESSED_BASELINE,
  SERVER_FRAME_HELLO,
  openShard,
  type Codec,
  type ConnectOptions,
  type SchemaDescriptor,
  type Transport,
  type TransportHandlers,
} from "@argus-labs/world";
import { PositionCorrection, bindTable } from "@argus-labs/world/three";

interface Player {
  name: string;
  score: bigint;
}

const codecPlayer: Codec<Player> = {
  read: (r) => {
    const n = r.readArrayHeader();
    const name = n > 0 ? r.readString() : "";
    const score = n > 1 ? r.readInt64() : 0n;
    for (let i = 2; i < n; i++) r.skip();
    return { name, score };
  },
  write: (w, v) => {
    w.writeArrayHeader(2);
    w.writeString(v.name);
    w.writeInt64(v.score);
  },
};

const SCHEMA: SchemaDescriptor = {
  protocolVersion: 4,
  schemaHash: "pkg-check",
  schemaRevision: 1n,
  acceptedHashes: [],
};

let handlers: TransportHandlers | undefined;
const transport: Transport = {
  connect(_url, h) { handlers = h; },
  send() {},
  close() {},
};

function connect(options: ConnectOptions) {
  return openShard(options, SCHEMA, (s) => ({
    maps: {
      players: s.map<bigint, Player>(
        1,
        "game.Player",
        { read: (r) => r.readUint64(), write: (w, v) => w.writeUint64(v) },
        codecPlayer,
      ),
    },
    vars: {},
    playerVars: {},
    commands: {},
    events: {},
  }));
}

const game = connect({ url: "ws://local", devPlayer: "pkg", transport });
handlers!.onOpen();

// Send ServerHello(OK)
{
  const w = new MsgPackWriter();
  w.writeArrayHeader(2);
  w.writeUint(SERVER_FRAME_HELLO);
  w.writeArrayHeader(6);
  w.writeUint(HELLO_OK);
  w.writeString(SCHEMA.schemaHash);
  w.writeUint64(1n);
  w.writeUint(20);
  w.writeString("s-pkg");
  w.writeString("");
  handlers!.onMessage(w.toUint8Array());
}

// Send CompressedBaseline
{
  const rows = new MsgPackWriter();
  rows.writeArrayHeader(1);
  rows.writeArrayHeader(2);
  rows.writeUint64(42n);
  codecPlayer.write(rows, { name: "alice", score: 9007199254740993n });

  const body = new MsgPackWriter();
  body.writeArrayHeader(5);
  body.writeUint64(7n);
  body.writeBool(false);
  body.writeArrayHeader(1);
  body.writeArrayHeader(2);
  body.writeUint(1);
  body.writeBytes(rows.toUint8Array());
  body.writeArrayHeader(0);
  body.writeArrayHeader(0);

  const frame = new MsgPackWriter();
  frame.writeArrayHeader(2);
  frame.writeUint(SERVER_FRAME_COMPRESSED_BASELINE);
  frame.writeArrayHeader(1);
  frame.writeBytes(new Uint8Array(deflateRawSync(body.toUint8Array())));
  handlers!.onMessage(frame.toUint8Array());
}

await game.ready;
assert.equal(game.tick, 7n);
assert.equal(game.maps.players.get(42n)?.name, "alice");
assert.equal(game.maps.players.get(42n)?.score, 9007199254740993n);

const scene = new Scene();
const views = bindTable(game.maps.players, scene, { create: () => new Group() });
assert.equal(views.size, 1);
views.dispose();

assert.ok(new FixedStepClock().advance(0.1, 0.05) === 2);
assert.ok(new MotionBuffer<number>() instanceof MotionBuffer);
assert.ok(new InputStream<number, number>({ simulate: (s, i) => s + i, send: async () => {} }) instanceof InputStream);
assert.ok(new Prediction<number, number>(async () => {}, (s, i) => s + i) instanceof Prediction);
assert.ok(new PositionCorrection() instanceof PositionCorrection);
game.close();
console.log("Package consumer check passed!");
`,
  );

  npm(consumer, "install", "--no-audit", "--no-fund");

  // Confirm installed @argus-labs/world has zero transitive runtime deps
  const installedPkg = JSON.parse(
    readFileSync(join(consumer, "node_modules/@argus-labs/world/package.json"), "utf8"),
  );
  assert.equal(installedPkg.dependencies, undefined, "Packed tarball must declare zero dependencies");

  npm(consumer, "run", "build");
  execFileSync(process.execPath, ["dist/check.js"], { cwd: consumer, stdio: "inherit" });
} finally {
  rmSync(consumer, { recursive: true, force: true });
}
