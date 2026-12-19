import * as T from "three";
import type { Lagoon } from "./pilot.ts";

export const colors = [0xff6036, 0x36ebba, 0xbb93ff, 0xffcd39];
const white = 0xfff6d9;
const ink = 0x153c55;
const red = 0xf64b33;
const material = new T.MeshLambertMaterial({ vertexColors: true, flatShading: true });

// Bake static props into a single mesh, including all of their vertex colours.
class Model {
  private points: number[] = [];
  private colors: number[] = [];

  part(geometry: T.BufferGeometry, color: number, x: number, y: number, z: number) {
    const tint = new T.Color(color);
    const positions = geometry.getAttribute("position");
    const indexes = geometry.index;
    const n = indexes?.count ?? positions.count;
    for (let i = 0; i < n; i++) {
      const v = indexes ? indexes.getX(i) : i;
      this.points.push(x + positions.getX(v), y + positions.getY(v), z + positions.getZ(v));
      this.colors.push(tint.r, tint.g, tint.b);
    }
    geometry.dispose();
  }

  box(color: number, x: number, y: number, z: number, w: number, h: number, d: number, angle = 0) {
    this.part(new T.BoxGeometry(w, h, d).rotateY(angle), color, x, y, z);
  }

  round(color: number, x: number, y: number, z: number, r: number, top: number, h: number, sides = 12) {
    this.part(new T.CylinderGeometry(top, r, h, sides), color, x, y, z);
  }

  stone(color: number, x: number, y: number, z: number, r: number, squash = 1) {
    this.part(new T.DodecahedronGeometry(r).scale(1, squash, 0.91).rotateY(x * 3), color, x, y, z);
  }

  mesh() {
    const geometry = new T.BufferGeometry();
    geometry.setAttribute("position", new T.Float32BufferAttribute(this.points, 3));
    geometry.setAttribute("color", new T.Float32BufferAttribute(this.colors, 3));
    geometry.computeVertexNormals();
    const mesh = new T.Mesh(geometry, material);
    mesh.castShadow = true;
    mesh.receiveShadow = true;
    return mesh;
  }
}

function palm(m: Model, x: number, z: number, size: number) {
  const top = 0.32 + size * 1.18;
  m.part(
    new T.CylinderGeometry(0.055 * size, 0.094 * size, 1.23 * size, 7).rotateZ(-0.17),
    0x925234,
    x + 0.1 * size,
    0.32 + 0.6 * size,
    z,
  );
  for (let i = 0; i < 9; i++) {
    const crown = i >= 6;
    const length = size * (crown ? 0.66 : 0.98);
    const angle = i * 2.4 + z;
    const leaf = new T.OctahedronGeometry(1).scale(length / 2, 0.075 * size, 0.183 * size);
    leaf
      .rotateZ(crown ? 0.52 : -0.22)
      .translate(length * 0.41, crown ? 0.16 * size : 0, 0)
      .rotateY(angle);
    m.part(leaf, [0x09916c, 0x25b670, 0x4fcf66, 0x93d952][i % 4], x + 0.2 * size, top, z);
  }
  for (const offset of [-0.09, 0.075])
    m.stone(0xba612a, x + 0.18 * size + offset, top - 0.12, z + 0.08, 0.103 * size);
}

function lighthouse(m: Model, x: number, z: number) {
  m.round(0xc49267, x, 0.43, z, 0.73, 0.66, 0.4);
  for (let i = 0; i < 5; ++i) {
    m.round(i % 2 ? white : red, x, 0.83 + 0.44 * i, z, 0.54 - 0.044 * i, 0.5 - 0.044 * i, 0.445);
  }
  m.box(ink, x, 0.96, z + 0.49, 0.27, 0.59, 0.1);
  m.box(ink, x, 2.18, z + 0.38, 0.17, 0.24, 0.09);
  m.round(ink, x, 2.89, z, 0.54, 0.54, 0.16);
  m.round(0xffc344, x, 3.2, z, 0.316, 0.316, 0.49);
  for (let i = 0; i < 6; ++i)
    m.round(
      ink,
      x + 0.31 * Math.cos((i * Math.PI) / 3),
      3.2,
      z + 0.31 * Math.sin((i * Math.PI) / 3),
      0.035,
      0.035,
      0.5,
      5,
    );
  m.round(red, x, 3.6, z, 0.56, 0.12, 0.39);
  m.round(ink, x, 3.95, z, 0.05, 0.04, 0.44);
  m.stone(white, x, 4.21, z, 0.095);
}

function island(m: Model, x: number, z: number, r: number, index: number) {
  m.round(0xc69965, x, 0.01, z, r, r * 0.91, 0.29, 17);
  m.round(0xffdf93, x, 0.17, z, r * 0.98, r * 0.83, 0.29, 17);
  m.round(0x7ec951, x - 0.075 * r, 0.26, z - 0.07 * r, r * 0.72, r * 0.62, 0.24, 15);
  for (let i = 0; i < 12; i++) {
    const angle = i * 2.4 + x;
    const size = (0.14 + (i % 4) * 0.052) * r;
    const stone = i % 3 === 0;
    const ring = r * (stone ? 0.86 : 0.53);
    m.stone(
      stone ? 0xbba48b : i % 2 ? 0x419e52 : 0x97d942,
      x + ring * Math.cos(angle),
      stone ? 0.075 : 0.35,
      z + ring * Math.sin(angle),
      size,
      stone ? 0.82 : 0.78,
    );
  }
  if (index === 0) {
    lighthouse(m, x - 0.25, z - 0.14);
    palm(m, x + 0.74, z + 0.15, 1.07);
    palm(m, x - 0.9, z + 0.43, 0.76);
    for (let i = 0; i < 6; i++) m.box(0xb87945, x - 0.06, 0.22, z + r * 0.71 + 0.155 * i, 0.58, 0.085, 0.14);
    for (const dx of [-0.28, 0.28]) m.round(0x67432a, x + dx, 0.2, z + r * 0.71 + 0.76, 0.054, 0.054, 0.5, 7);
  } else {
    palm(m, x - 0.14 * r, z - 0.06 * r, Math.min(1.5, r));
    if (r > 1) palm(m, x + 0.37 * r, z + 0.14 * r, r * 0.66);
  }
  m.round(0xdef7ef, x, 0.004, z, r + 0.14, r + 0.14, 0.01, 24);
}

export function coast(chart: Lagoon) {
  const m = new Model();
  chart.islands.forEach((rock, i) => island(m, rock.x / 100, rock.z / 100, rock.radius / 100 - 0.31, i));
  island(m, 14.8, -7.8, 2.7, 2);
  island(m, -14.9, 6.6, 2.54, 4);
  island(m, 8.3, 10.2, 2.35, 3);
  island(m, -6.2, -10.1, 2.24, 5);
  for (const side of [-1, 1]) {
    for (let i = -6; i <= 6; i++) buoy(m, i * 2.08, side * 7.75, i % 2 === 0);
    for (let i = -3; i <= 3; i++) buoy(m, side * 12.87, i * 2.1, i % 2 !== 0);
  }
  return m.mesh();
}

function buoy(m: Model, x: number, z: number, flag: boolean) {
  m.round(ink, x, 0.055, z, 0.152, 0.152, 0.11, 8);
  m.round(white, x, 0.17, z, 0.126, 0.108, 0.13, 8);
  m.round(red, x, 0.294, z, 0.109, 0.096, 0.125, 8);
  if (flag) {
    m.round(ink, x, 0.57, z, 0.02, 0.02, 0.47, 5);
    m.box(0xffd048, x + 0.135, 0.76, z, 0.31, 0.15, 0.036, -0.12);
  }
}

// The bow points towards local -Z. A dark rub rail separates the hull and deck.
export function boat(color: number) {
  const m = new Model();
  const hull = new T.Shape();
  hull.moveTo(0, -0.99);
  hull.lineTo(0.27, -0.63);
  hull.lineTo(0.39, -0.12);
  hull.lineTo(0.33, 0.71);
  hull.lineTo(-0.33, 0.71);
  hull.lineTo(-0.39, -0.12);
  hull.lineTo(-0.27, -0.63);
  hull.closePath();
  function layer(y: number, tint: number, scale: number, height: number) {
    const geometry = new T.ExtrudeGeometry(hull, { depth: height, bevelEnabled: false });
    geometry.scale(scale, scale, 1).rotateX(Math.PI / 2);
    m.part(geometry, tint, 0, y, 0);
  }
  layer(0.155, color, 0.9, 0.23);
  layer(0.2, ink, 1.01, 0.06);
  layer(0.29, white, 1, 0.09);
  layer(0.322, color, 0.88, 0.04);
  m.box(white, 0, 0.34, -0.534, 0.102, 0.036, 0.48);
  m.box(white, 0, 0.345, 0.13, 0.55, 0.065, 0.75);
  m.box(ink, 0, 0.39, 0.128, 0.51, 0.098, 0.69);
  m.box(0x38b0b8, 0, 0.51, -0.2, 0.55, 0.218, 0.11);
  m.box(white, 0, 0.625, -0.21, 0.59, 0.026, 0.115);
  m.box(0x574335, 0, 0.49, 0.27, 0.396, 0.18, 0.16);
  m.stone(white, 0, 0.6, 0.133, 0.18);
  m.stone(0xc67545, 0, 0.787, 0.073, 0.163);
  m.stone(color, 0, 0.86, 0.078, 0.18, 0.76);
  m.box(color, 0, 0.837, -0.053, 0.33, 0.046, 0.215);
  m.box(ink, 0, 0.765, -0.079, 0.27, 0.059, 0.055);
  m.box(ink, 0, 0.248, 0.754, 0.21, 0.29, 0.26);
  m.box(white, 0, 0.405, 0.761, 0.19, 0.032, 0.238);
  m.round(white, 0.274, 0.6, 0.51, 0.023, 0.018, 0.62, 5);
  m.box(color, 0.275, 0.85, 0.698, 0.046, 0.198, 0.343);
  for (const side of [-1, 1]) {
    m.round(white, side * 0.297, 0.294, -0.105, 0.04, 0.04, 0.11, 6);
    m.round(white, side * 0.297, 0.294, 0.42, 0.04, 0.04, 0.11, 6);
    m.box(0xf99722, side * 0.275, 0.365, 0.065, 0.055, 0.075, 0.26);
  }
  const mesh = m.mesh();
  mesh.castShadow = false;
  return mesh;
}

export function beacon() {
  const group = new T.Group();
  const glow = new T.MeshBasicMaterial({ color: 0xffe450, transparent: true, opacity: 0.72, depthWrite: false });
  const rim = new T.Mesh(new T.RingGeometry(1.26, 1.38, 48), glow);
  rim.rotation.x = -Math.PI / 2;
  rim.position.y = 0.03;
  const fill = new T.Mesh(
    new T.CircleGeometry(1.24, 48),
    new T.MeshBasicMaterial({ color: 0xffcc38, opacity: 0.24, transparent: true, depthWrite: false }),
  );
  fill.rotation.x = -Math.PI / 2;
  fill.position.y = 0.02;
  group.add(rim, fill);
  const m = new Model();
  m.round(ink, 0, 0.15, 0, 0.44, 0.44, 0.17, 10);
  m.round(0xff781a, 0, 0.25, 0, 0.431, 0.376, 0.15, 10);
  m.round(white, 0, 0.355, 0, 0.345, 0.29, 0.08, 10);
  m.part(new T.OctahedronGeometry(0.54).scale(0.84, 1.2, 0.84), 0xffae12, 0, 1.28, 0);
  const gem = m.mesh();
  gem.castShadow = false;
  const halo = new T.Mesh(new T.TorusGeometry(0.764, 0.058, 7, 32), new T.MeshBasicMaterial({ color: 0xffed85 }));
  halo.position.y = 1.28;
  halo.rotation.x = -0.74;
  group.add(gem, halo);
  return {
    group,
    animate(time: number) {
      gem.rotation.y = time * 2.3;
      const offset = Math.sin(time * 3.2);
      gem.position.y = 0.078 * offset;
      halo.position.y = 1.28 + gem.position.y;
      rim.scale.setScalar(1 + offset * 0.049);
      glow.opacity = 0.8 + 0.19 * offset;
    },
  };
}
