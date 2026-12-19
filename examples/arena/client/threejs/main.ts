import * as T from "three";
import { Prediction, type TableWatchHandler } from "@argus-labs/world";
import { bindTable } from "@argus-labs/world/three";
import { connect } from "./generated/game.gen.ts";

const scene = new T.Scene();
const camera = new T.OrthographicCamera(-10, 10, 5, -5, 0.1, 100);
camera.position.set(0, 7, 11);
camera.lookAt(0, 0, 0);
const renderer = new T.WebGLRenderer({
  canvas: document.querySelector("canvas")!,
  antialias: true,
  alpha: true,
});
function resize() {
  const aspect = innerWidth / innerHeight;
  camera.right = Math.max(9.5, 4 * aspect);
  camera.left = -camera.right;
  camera.top = camera.right / aspect;
  camera.bottom = -camera.top;
  camera.updateProjectionMatrix();
  renderer.setPixelRatio(Math.min(devicePixelRatio, 2));
  renderer.setSize(innerWidth, innerHeight);
}
resize();
window.addEventListener("resize", resize);
const sun = new T.DirectionalLight(0xfff4de, 2.5);
sun.position.set(-4, 8, 4);
scene.add(sun, new T.HemisphereLight(0xffffff, 0x7368ed, 1.9));
const pad = new T.BoxGeometry(0.92, 0.38, 1.5);
const surface = new T.MeshStandardMaterial({ color: 0x515590 });
for (let x = -8; x <= 8; x++) {
  const tile = new T.Mesh(pad, surface);
  tile.position.set(x, -0.2, 0);
  scene.add(tile);
}
const prize = new T.Mesh(
  new T.OctahedronGeometry(0.55),
  new T.MeshStandardMaterial({ color: 0xffbd24, emissive: 0x8a4800, flatShading: true }),
);
scene.add(prize);
const ball = new T.SphereGeometry(0.48);
const mint = new T.MeshStandardMaterial({ color: 0x3eeebf });
const coral = new T.MeshStandardMaterial({ color: 0xff6947 });
const status = document.getElementById("status")!;
const goal = document.getElementById("goal")!;
let live = false;

function wsURL() {
  return (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/ws";
}

async function play() {
  const game = connect({
    url: wsURL(),
    devPlayer: "web-" + crypto.getRandomValues(new Uint32Array(1))[0],
    reconnect: true,
  });
  let endError: Error | undefined;
  let resolveClosed!: () => void;
  const closed = new Promise<void>((r) => {
    resolveClosed = r;
  });
  game.onStatus((s) => {
    live = s === "connected";
    if (!live) status.textContent = s === "reconnecting" ? "Reconnecting" : "Offline";
  });
  game.onEnd((end) => {
    if (end.terminal) {
      endError = new Error(end.message || end.kind);
      resolveClosed();
    }
  });
  await game.ready;
  try {
    const movement = new Prediction<number, number>(
      (direction) => game.commands.gameMove({ direction }),
      (x, d) => x + d,
    );
    const local = game.playerVars.gameLocal;
    const racers = game.maps.gameRacer;
    let joining = false;
    let joinError: unknown;
    async function join() {
      joining = true;
      try {
        await game.commands.gameJoin({});
      } catch (error) {
        if (!live) return;
        joinError = error;
        game.close();
        resolveClosed();
      } finally {
        joining = false;
      }
    }
    racers.watch((keys, reset) => {
      if (!keys || reset || !local.has()) movement.reset();
    });
    const localOwner = {
      has: (id: bigint) => local.get()?.id === id,
      watch: (fn: TableWatchHandler<bigint>) => local.onChange(() => fn(null, false)),
    };
    const views = bindTable(racers, scene, {
      owner: localOwner,
      create: () => new T.Mesh(ball, coral),
      ownership: (obj, mine) => {
        obj.material = mine ? mint : coral;
        obj.position.y = 0.55;
      },
      renderOwner: (obj, row) => {
        obj.position.x = movement.sample(row.x);
      },
      interpolate: (obj, { previous, current, alpha }) => {
        obj.position.x = T.MathUtils.lerp(previous.x, current.x, alpha);
      },
    });
    function move(direction: number) {
      if (!live || !local.has()) return;
      movement.submit(game.tick, direction).catch((error: unknown) => {
        if (error instanceof Error && error.message === "blocked") return;
        goal.textContent = String(error);
      });
    }
    const [left, right] = document.querySelectorAll("button");
    left.onclick = () => move(-1);
    right.onclick = () => move(1);
    window.onkeydown = (e) => {
      if (e.repeat) return;
      if (e.key === "ArrowLeft") move(-1);
      if (e.key === "ArrowRight") move(1);
    };
    renderer.setAnimationLoop((time) => {
      views.render();
      const winner = game.vars.gamePrize.get()?.winner ?? 0;
      prize.visible = !winner;
      prize.rotation.y = time * 0.002;
      prize.position.y = 0.86 + Math.sin(time * 0.004) * 0.12;
      if (live && !local.has()) {
        status.textContent = "Joining";
        if (!joining) void join();
      } else if (live) {
        status.textContent = views.size + " in view";
        goal.textContent = winner
          ? winner === local.get()?.side
            ? "You won the gold!"
            : "Your rival won the gold."
          : "Reach the gold before your rival.";
      }
      renderer.render(scene, camera);
    });
    await closed;
    renderer.setAnimationLoop(null);
    views.dispose();
    if (joinError) throw joinError;
    if (endError) throw endError;
  } finally {
    game.close();
  }
}
play().catch((error: unknown) => {
  live = false;
  status.textContent = "Offline";
  goal.textContent = String(error);
});
