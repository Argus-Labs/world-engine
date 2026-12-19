import { MotionBuffer, Prediction, type Sample } from "@argus-labs/world";
import * as T from "three";
import type { connect, GameFlight } from "./generated/game.gen.ts";

export const canvas = document.querySelector("canvas")!;
const renderer = new T.WebGLRenderer({ canvas, alpha: true, antialias: true });
renderer.setPixelRatio(Math.min(devicePixelRatio, 2));
const sky = new T.Scene();
const night = new T.Scene();
const camera = new T.PerspectiveCamera(48, 1, 0.1, 180);
const overhead = new T.OrthographicCamera(-5, 5, 5, -5, 0.1, 80);
camera.position.set(0, 3.7, 8);
camera.lookAt(0, 1, -14);
overhead.position.set(0, 14, 8);
overhead.lookAt(0, 1.15, 0);
sky.fog = new T.Fog(0xffbe94, 12, 62);
for (const stage of [sky, night]) {
  const key = new T.DirectionalLight(0xfff2d9, 2.45);
  key.position.set(-5, 9, -3);
  stage.add(new T.HemisphereLight(0xfff4ff, 0xe397cf, 1.72), key);
}

function mesh(
  parent: T.Object3D,
  geometry: T.BufferGeometry,
  color: number,
  x: number,
  y: number,
  z: number,
  lit = true,
) {
  const obj = new T.Mesh(
    geometry,
    lit ? new T.MeshStandardMaterial({ color, flatShading: true }) : new T.MeshBasicMaterial({ color }),
  );
  obj.position.set(x, y, z);
  parent.add(obj);
  return obj;
}
function orb(
  parent: T.Object3D,
  color: number,
  x: number,
  y: number,
  z: number,
  rx: number,
  ry: number,
  rz: number,
  lit = true,
) {
  const m = mesh(parent, new T.IcosahedronGeometry(1, 1), color, x, y, z, lit);
  m.scale.set(rx, ry, rz);
  return m;
}

const sun = mesh(sky, new T.CircleGeometry(8, 80), 0xfff3bc, 0, -1, -54, false);
sun.material.fog = false;
const ground = mesh(sky, new T.PlaneGeometry(200, 200), 0x995689, 0, -1, 0, false);
ground.rotation.x = -Math.PI / 2;
const cliffs: T.Group[] = [];
for (let i = 0; i < 24; i++) {
  const group = new T.Group();
  group.position.set((i % 2 ? 1 : -1) * (8.7 + Math.sin(i * 43) * 0.8), -1, 7 - Math.floor(i / 2) * 5);
  const height = 3 + Math.sin(i * 13) * 1.8 + Math.cos(i * 7);
  mesh(group, new T.CylinderGeometry(1.7, 3.4, height, 7), i % 3 ? 0xb05370 : 0x85457a, 0, height / 2, 0);
  mesh(group, new T.CylinderGeometry(1.7, 1.84, 0.38, 7), 0xff9862, 0, height, 0);
  orb(group, 0x703c77, i % 2 ? 1 : -1, 1, -2, 2.4, 2.8, 2.4);
  sky.add(group);
  cliffs.push(group);
}
const streaks = Array.from({ length: 60 }, (_, i) =>
  mesh(sky, new T.BoxGeometry(0.035, 0.025, 1 + (i % 4)), 0xffac91, Math.sin(i * 32) * 4, -0.98, 6 - i, false),
);
const scenery = [...cliffs, ...streaks];
const glider = new T.Group();

for (const side of [-1, 1]) {
  const wing = new T.BufferGeometry();
  wing.setAttribute(
    "position",
    new T.Float32BufferAttribute(
      [
        0, 0, -1.35, side * 1.65, 0.23, 0.65, 0, 0.2, 0.31,
        0, 0, -1.35, side * 1.65, 0.23, 0.65, 0, -0.12, 0.46,
      ],
      3,
    ),
  );
  wing.computeVertexNormals();
  const w = mesh(glider, wing, 0xffeed2, 0, 0, 0);
  w.material.side = T.DoubleSide;
  orb(glider, 0xf94b4d, side * 0.58, 0.1, 0.27, 0.14, 0.16, 0.61);
  orb(glider, 0xffed97, side * 0.58, 0.1, 0.82, 0.08, 0.08, 0.22, false);
}
orb(glider, 0xf95237, 0, 0.05, 0, 0.28, 0.24, 1.21);
orb(glider, 0x293061, 0, 0.22, -0.2, 0.19, 0.2, 0.52);
const ring = new T.Group();

for (const [radius, width, color] of [
  [1.45, 0.17, 0xff812d],
  [1.45, 0.09, 0xfffaab],
  [1.23, 0.022, 0xfff3c0],
]) {
  mesh(ring, new T.TorusGeometry(radius, width, 8, 60), color, 0, 0, width === 0.09 ? 0.13 : 0, false);
}
for (let i = 0; i < 8; i++) {
  const a = (i * Math.PI) / 4;
  mesh(ring, new T.OctahedronGeometry(0.115), 0xfffaac, Math.cos(a) * 1.84, Math.sin(a) * 1.84, 0, false);
}

const stars = new T.BufferGeometry();
stars.setAttribute(
  "position",
  new T.Float32BufferAttribute(
    Array.from({ length: 850 }, (_, i) => [
      Math.sin(i * 73) * 14,
      -3 + Math.sin(i * 45),
      Math.cos(i * 14) * 15,
    ]).flat(),
    3,
  ),
);
night.add(new T.Points(stars, new T.PointsMaterial({ color: 0xdedfff, size: 2 })));
const board = new T.Group();
night.add(board);
const tiles = Array.from({ length: 9 }, (_, i) => {
  const pod = new T.Group();
  board.add(pod);
  pod.position.set(((i % 3) - 1) * 2, 0, (Math.floor(i / 3) - 1) * 2);
  mesh(pod, new T.CylinderGeometry(0.94, 0.46, 0.68, 8), 0x494076, 0, -0.35, 0);
  mesh(pod, new T.CylinderGeometry(0.97, 0.96, 0.1, 8), 0x9e85cd, 0, -0.05, 0);
  mesh(pod, new T.CylinderGeometry(0.9, 0.93, 0.12, 8), 0x22566b, 0, 0.04, 0);
  const flower = new T.Group();
  pod.add(flower);
  for (let j = 0; j < 8; j++) {
    const a = (j * Math.PI) / 4;
    const leaf = orb(pod, 0x30bfa6, 0.5 * Math.cos(a), 0.17, 0.5 * Math.sin(a), 0.32, 0.09, 0.14);
    leaf.rotation.y = -a;
    const petal = orb(
      flower,
      j % 2 ? 0xff9e61 : 0xffdc85,
      0.35 * Math.cos(a),
      0.42,
      0.35 * Math.sin(a),
      0.38,
      0.14,
      0.19,
    );
    petal.rotation.y = -a;
    petal.rotation.order = "YXZ";
    petal.rotation.z = 0.4;
  }
  orb(flower, 0xfff8b8, 0, 0.56, 0, 0.27, 0.17, 0.27, false);
  const bud = orb(pod, 0xb5a5ff, 0, 0.38, 0, 0.27, 0.4, 0.27);
  return { pod, flower, bud, open: false };
});

export function pick(x: number, y: number) {
  const ray = new T.Raycaster();
  ray.setFromCamera(new T.Vector2((x / innerWidth) * 2 - 1, 1 - (y / innerHeight) * 2), overhead);
  const hit = ray.intersectObjects(tiles.map((t) => t.pod))[0];
  if (!hit) return -1;
  let root = hit.object;
  while (root.parent && root.parent !== board) root = root.parent;
  return tiles.findIndex((t) => t.pod === root);
}

function resize() {
  renderer.setSize(innerWidth, innerHeight);
  const aspect = innerWidth / innerHeight;
  camera.aspect = aspect;
  camera.fov = (2 * Math.atan(Math.max(0.445, 0.54 / aspect)) * 180) / Math.PI;
  camera.updateProjectionMatrix();
  overhead.top = Math.max(5.9, 3.35 / aspect);
  overhead.bottom = -overhead.top;
  overhead.right = overhead.top * aspect;
  overhead.left = -overhead.right;
  overhead.updateProjectionMatrix();
}
resize();
window.addEventListener("resize", resize);

class FlightView extends T.Group {
  ship = glider.clone();
  gate = ring.clone();
  constructor() {
    super();
    this.add(this.ship, this.gate);
  }
}

const activeFlight = new FlightView();
const preview = new FlightView();
sky.add(preview, activeFlight);
activeFlight.visible = false;
let time = 0;
let dt = 0;

function position(view: FlightView, sample?: Sample<GameFlight>, lane?: number) {
  const { ship, gate } = view;
  const flight = sample?.current;
  const x = (lane ?? flight?.lane ?? 0) * 2.45;
  ship.position.x = T.MathUtils.damp(ship.position.x, x, 15, dt);
  ship.rotation.z = (ship.position.x - x) * 0.22;
  ship.position.y = 1.38 + Math.sin(time * 0.003) * 0.065;
  let progress = flight?.progress ?? 37;
  if (sample && sample.previous.progress <= progress) {
    progress = T.MathUtils.lerp(sample.previous.progress, progress, sample.alpha);
  }
  gate.position.set((flight?.target ?? 0) * 2.45, 1.38, -18 * (1 - progress / 100));
  gate.rotation.z = time * 0.00055;
}

type Game = ReturnType<typeof connect>;
export function bindScene(game: Game) {
  const motion = new MotionBuffer<GameFlight>();
  const steering = new Prediction<number, { direction: number }>(
    (input) => game.commands.gameSteer(input),
    (lane, { direction }) => T.MathUtils.clamp(lane + direction, -1, 1),
  );
  const unsubFlight = game.playerVars.gameFlight.onChange((flight) => {
    if (!flight) {
      motion.clear();
      steering.reset();
      return;
    }
    motion.track(game.tick, flight, performance.now() / 1000);
  });
  const unsubGarden = game.playerVars.gameGarden.onChange((garden) => {
    if (!garden) return;
    tiles.forEach((tile, i) => {
      tile.open = (garden.bloom & (1 << i)) !== 0;
    });
  });
  const unsubReset = game.onReset(() => {
    motion.clear();
    steering.reset();
  });
  return {
    game,
    motion,
    steering,
    dispose() {
      unsubFlight();
      unsubGarden();
      unsubReset();
    },
  };
}

export function draw(now: number, scene?: ReturnType<typeof bindScene>) {
  dt = Math.min(0.06, (now - time) / 1000);
  time = now;
  const garden = scene?.game.playerVars.gameGarden.get();
  if (garden) {
    tiles.forEach(({ pod, flower, bud, open }, i) => {
      pod.position.y = Math.sin(time * 0.002 + i) * 0.045;
      flower.scale.setScalar(T.MathUtils.damp(flower.scale.x, open ? 1 : 0.001, 18, dt));
      bud.scale.set(0.27, 0.4, 0.27).multiplyScalar(1 - flower.scale.x);
    });
    renderer.render(night, overhead);
    return;
  }
  const flight = scene?.game.playerVars.gameFlight.get();
  activeFlight.visible = !!flight;
  preview.visible = !flight;
  const step = scene && scene.game.tickRate > 0 ? 1 / scene.game.tickRate : 0.05;
  const sample = flight && scene ? scene.motion.sampleAt(now / 1000, step) : undefined;
  if (flight && scene && sample) {
    position(activeFlight, sample, scene.steering.sample(sample.current.lane));
  } else {
    position(preview);
  }
  const tickRate = scene?.game.tickRate ?? 20;
  const speed = flight && !flight.done ? ((2 + Math.floor(flight.score / 3)) * tickRate * 18) / 100 : 1;
  for (const part of scenery) {
    part.position.z += speed * dt;
    if (part.position.z > 10) part.position.z -= 60;
  }
  renderer.render(sky, camera);
}
