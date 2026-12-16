import * as T from "three";
import { bindTable, PositionCorrection } from "@argus-labs/world/three";
import { beacon, boat, coast, colors } from "./models.ts";
import { celebration, foam, ocean } from "./sea.ts";
import { pilot, type Game, type Skiff } from "./pilot.ts";

type Boat = ReturnType<typeof boat>;
export function stage(canvas: HTMLCanvasElement, game: Game) {
  const renderer = new T.WebGLRenderer({ canvas, antialias: true, powerPreference: "high-performance" });
  renderer.shadowMap.enabled = true;
  renderer.shadowMap.type = T.PCFSoftShadowMap;
  renderer.shadowMap.autoUpdate = false;
  renderer.shadowMap.needsUpdate = true;
  const camera = new T.OrthographicCamera(-1, 1, 1, -1, 0.1, 100);
  const scene = new T.Scene();
  const light = new T.DirectionalLight(0xfff3df, 2.28);
  light.position.set(-8, 16, 6);
  light.castShadow = true;
  light.shadow.mapSize.set(1536, 1536);
  Object.assign(light.shadow.camera, { left: -19, right: 19, bottom: -17, top: 17, near: 1, far: 50 });
  light.shadow.camera.updateProjectionMatrix();
  light.shadow.normalBias = 0.025;
  const chart = game.singletons.Lagoon();
  const { water, tide } = ocean(chart);
  scene.add(new T.HemisphereLight(0xfff8ed, 0x86cbda, 1.76), light, water, coast(chart));
  const target = beacon();
  const splash = celebration(scene);
  const correction = new PositionCorrection();
  const vector = (row: Skiff) => new T.Vector3(row.X / 100, 0, row.Z / 100);
  const driver = pilot(
    game,
    (a, b) => {
      if (a.X !== b.X || a.Z !== b.Z) correction.preserve(vector(a), vector(b), 0.65);
    },
    () => correction.clear(),
  );
  const demo = boat(colors[0]);
  const demoWake = foam(scene);
  const rings = new T.Mesh(
    new T.RingGeometry(0.88, 0.92, 42).rotateX(-Math.PI / 2),
    new T.MeshBasicMaterial({ color: 0xf9fff1, transparent: true, opacity: 0.72 }),
  );
  const arrow = new T.Mesh(new T.ConeGeometry(0.14, 0.32, 3), new T.MeshBasicMaterial({ color: 0xffffff }));
  arrow.rotation.x = -Math.PI / 2;
  const aim = new T.Vector3();
  scene.add(target.group, rings, arrow, demo);
  const wakes = new Map<Boat, ReturnType<typeof foam>>();
  const focus = new T.Vector3();
  let playing = false,
    delta = 0,
    time = 0;

  let ratio = Math.min(1.5, devicePixelRatio);
  let elapsed = 0,
    frames = 0;
  let round = 0;
  function resize() {
    renderer.setPixelRatio(ratio);
    renderer.setSize(innerWidth, innerHeight, false);
    const aspect = innerWidth / innerHeight;
    camera.top = playing ? Math.max(7.94, Math.min(10.3, 13.6 / aspect)) : aspect < 1 ? 7.4 : 4.65;
    camera.bottom = -camera.top;
    camera.right = camera.top * aspect;
    camera.left = -camera.right;
    camera.updateProjectionMatrix();
  }
  window.addEventListener("resize", resize);
  resize();

  function place(model: Boat, row: Skiff, position: T.Vector3) {
    model.visible = playing;
    if (!playing) return;
    model.position.copy(position);
    model.position.y = 0.027 + 0.034 * Math.sin(time * 3.6 + row.Seat * 4.1);
    const speed = Math.hypot(row.VX, row.VZ) / 23;
    if (speed > 0.03) {
      const heading = Math.atan2(-row.VX, -row.VZ);
      const turn = heading - model.rotation.y;
      model.rotation.y += Math.atan2(Math.sin(turn), Math.cos(turn)) * (1 - Math.exp(-18 * delta));
    }
    model.rotation.x = 0.036 * Math.cos(time * 4) + 0.054 * speed;
    model.rotation.z = 0.038 * Math.sin(time * 3.2 + row.Seat);
    wakes.get(model)?.add(model, speed, delta);
  }

  const views = bindTable(game.tables.Skiff, scene, {
    owner: game.tables.Helm,
    create: (_, row) => {
      const model = boat(colors[row.Seat]);
      wakes.set(model, foam(scene));
      return model;
    },
    release: (model) => {
      wakes.get(model)?.dispose();
      wakes.delete(model);
      model.geometry.dispose();
    },
    renderOwner: (model, row) => {
      const state = driver.state ?? row;
      const pos = correction.apply(vector(state), delta);
      place(model, state, pos);
      rings.position.set(pos.x, 0.026, pos.z);
      const heading = model.rotation.y;
      arrow.rotation.order = "YXZ";
      arrow.rotation.y = heading;
      arrow.position.set(pos.x - 1.13 * Math.sin(heading), 0.09, pos.z - 1.13 * Math.cos(heading));
    },
    interpolate: (model, { previous, current, alpha }) => {
      place(model, current, vector(previous).lerp(vector(current), alpha));
    },
  });

  function draw(dt: number, active: boolean) {
    // Keep the HUD at native resolution. Shed water pixels first on slower devices.
    frames++;
    elapsed += dt;
    const ceiling = Math.min(1.5, devicePixelRatio);
    if (elapsed >= 1.2) {
      const fps = frames / elapsed;
      const next = fps < 29 ? Math.max(0.5, ratio * 0.75) : fps >= 56 ? Math.min(ceiling, ratio + 0.125) : ratio;
      if (next !== ratio) {
        ratio = next;
        renderer.setPixelRatio(ratio);
      }
      elapsed = frames = 0;
    }
    delta = dt;
    time += dt;
    tide.value = time;
    if (playing !== active) {
      playing = active;
      resize();
    }
    const race = game.singletons.Course();
    if (race.Round !== round) {
      round = race.Round;
      for (const id of game.tables.Skiff.keys()) views.snap(id);
    }
    const me = driver.state;
    target.group.visible = active && race.Finished === 0n;
    target.group.position.set(race.X / 100, 0, race.Z / 100);
    target.animate(time);
    demo.visible = !active;
    rings.visible = arrow.visible = active && !!me;
    if (!active) {
      const a = time * 0.58 + 0.9;
      demo.position.set(-6.8 + Math.cos(a) * 3.33, 0.032, -0.9 + Math.sin(a) * 3);
      demo.rotation.y = Math.PI - a;
      demo.rotation.z = -0.17;
      demoWake.add(demo, 1, dt);
      focus.set(
        innerWidth < innerHeight ? -6.8 : -6.8 - camera.right * 0.37,
        0,
        innerWidth < innerHeight ? 3.1 : -0.35,
      );
    } else if (me) {
      const horizontal = Math.max(0, 13.6 - camera.right);
      const x = T.MathUtils.clamp(me.X / 100, -horizontal, horizontal);
      focus.lerp(aim.set(x, 0, 0), 1 - Math.exp(-8 * dt));
    }
    camera.position.copy(focus);
    camera.position.y = 25;
    camera.position.z += active ? 13 : 22;
    camera.lookAt(focus);
    demoWake.draw(dt);
    views.render();
    for (const wake of wakes.values()) wake.draw(dt);
    splash.draw(dt);
    renderer.render(scene, camera);
  }

  return {
    draw,
    driver,
    renderer,
    collect: (x: number, z: number) => splash.pop(x / 100, z / 100),
    destination: () => aim.copy(target.group.position).project(camera),
    direction(clientX: number, clientY: number) {
      const me = driver.state;
      if (!me) return { x: 0, z: 0 };
      aim.set((clientX * 2) / innerWidth - 1, 1 - (clientY * 2) / innerHeight, 0).unproject(camera);
      const ray = camera.getWorldDirection(new T.Vector3());
      aim.addScaledVector(ray, -aim.y / ray.y);
      return { x: aim.x - me.X / 100, z: aim.z - me.Z / 100 };
    },
    dispose() {
      views.dispose();
      window.removeEventListener("resize", resize);
      demoWake.dispose();
      scene.traverse((obj) => {
        if (obj instanceof T.Mesh) {
          obj.geometry.dispose();
          if (Array.isArray(obj.material)) for (const m of obj.material) m.dispose();
          else obj.material.dispose();
        }
      });
      light.shadow.dispose();
      renderer.dispose();
    },
  };
}
