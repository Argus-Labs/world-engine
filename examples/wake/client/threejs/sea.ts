import * as T from "three";
import type { Lagoon } from "./pilot.ts";

export function ocean(chart: Lagoon) {
  const tide = { value: 0 };
  const water = new T.Mesh(
    new T.PlaneGeometry(100, 90),
    new T.ShaderMaterial({
      uniforms: {
        tide,
        islands: { value: chart.Islands.map((i) => new T.Vector3(i.X / 100, i.Z / 100, i.Radius / 100)) },
      },
      vertexShader: `
      varying vec2 spot;
      void main() {
        spot = vec2(position.x, -position.y);
        gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.);
      }`,
      fragmentShader: `
      varying vec2 spot;
      uniform float tide;
      uniform vec3 islands[4];
      void main() {
        vec2 p = spot;
        float swell = .22 * sin(.91*p.x - .83*p.y + tide*.96)
          + .15 * cos(1.22*p.x + 1.44*p.y + tide*.8);
        float shore = 20.;
        for (int i=0; i<4; i++) {
          shore = min(shore, length(p-islands[i].xy) - islands[i].z);
        }
        float shallow = 1. - smoothstep(.12,4.3,shore + swell);
        vec3 sea = mix(vec3(.027,.42,.62), vec3(.029,.74,.74),
          .42+.19*sin(p.x*.33+p.y*.4)+.23*cos(p.y*.41 - p.x*.12)+swell*.17);
        sea = mix(sea, vec3(.35,.91,.78), shallow*.83);
        float foam = sin(shore*16. - tide*2.9 + swell*2.);
        sea += (1.-smoothstep(.0,1.55,shore)) * smoothstep(.65,1.,foam) * .22;
        float crest = sin(p.y*14.+swell*4.+tide*1.4) + cos(p.x*5.1-p.y*1.7+tide*.47);
        float glitter = smoothstep(1.74,1.95,crest) * (.4+.3*cos(p.x+p.y+tide));
        sea += vec3(.36,.4,.36) * glitter;
        float edge = max(abs(p.x)-12.72,abs(p.y)-7.62);
        sea = mix(sea,sea * vec3(.35,.65,.81),smoothstep(-.2,1.8,edge));
        if (abs(edge)<.026 && mod(p.x+p.y, .46)<.26) sea+=vec3(.54);
        gl_FragColor = vec4(sea,1.);
      }`,
    }),
  );
  water.rotation.x = -Math.PI / 2;
  return { water, tide };
}

// A fixed pool of world-space foam particles trails the actual curved path.
export function foam(scene: T.Scene) {
  const count = 128;
  const parts = new T.InstancedMesh(
    new T.CircleGeometry(1, 7).rotateX(-Math.PI / 2),
    new T.MeshBasicMaterial({ color: 0xc4fcf3, transparent: true, opacity: 0.74, depthWrite: false }),
    count,
  );
  parts.frustumCulled = false;
  parts.instanceMatrix.setUsage(T.DynamicDrawUsage);
  scene.add(parts);
  const marks = Array.from({ length: count }, () => ({ p: new T.Vector3(), life: 0, size: 0, vx: 0, vz: 0 }));
  const matrix = new T.Matrix4();
  let cursor = 0;
  let since = 0;
  parts.count = 0;
  return {
    add(boat: T.Object3D, speed: number, dt: number) {
      if (speed < 0.15) return;
      since += Math.min(0.08, dt);
      const theta = boat.rotation.y;
      const x = Math.sin(theta),
        z = Math.cos(theta);
      while (since > 0.022) {
        since -= 0.022;
        for (const side of [1, -1]) {
          const mark = marks[cursor++ % count];
          const width = side * (0.24 + Math.random() * 0.14);
          mark.p.set(boat.position.x + 0.56 * x + width * z, 0.018, boat.position.z + 0.56 * z - width * x);
          mark.life = 1;
          mark.vx = side * 0.97 * z + 0.29 * x;
          mark.vz = -side * 0.97 * x + 0.29 * z;
          mark.size = 0.09 + Math.min(0.135, speed * 0.08) * Math.random();
        }
      }
    },
    draw(dt: number) {
      parts.count = 0;
      for (const mark of marks) {
        mark.life -= dt * 1.45;
        if (mark.life <= 0) continue;
        mark.p.x += mark.vx * dt;
        mark.p.z += mark.vz * dt;
        const scale = mark.size * Math.sqrt(mark.life);
        matrix.makeScale(scale, 1, scale).setPosition(mark.p);
        parts.setMatrixAt(parts.count++, matrix);
      }
      parts.instanceMatrix.needsUpdate = true;
    },
    dispose() {
      scene.remove(parts);
      parts.geometry.dispose();
      parts.material.dispose();
      parts.dispose();
    },
  };
}

export function celebration(scene: T.Scene) {
  const particles = new T.InstancedMesh(new T.OctahedronGeometry(0.09), new T.MeshBasicMaterial(), 34);
  particles.frustumCulled = false;
  const origin = new T.Vector3();
  const pos = new T.Vector3();
  const matrix = new T.Matrix4();
  scene.add(particles);
  let age = 3;
  for (let i = 0; i < particles.count; i++)
    particles.setColorAt(i, new T.Color([0xffb91b, 0xfff4a5, 0xffffff][i % 3]));
  return {
    pop(x: number, z: number) {
      origin.set(x, 0.1, z);
      age = 0;
    },
    draw(dt: number) {
      age += dt;
      particles.visible = age < 0.83;
      if (!particles.visible) return;
      for (let i = 0; i < particles.count; i++) {
        const velocity = 4.2 + 1.4 * (i % 4);
        const radius = age * (2.5 + (i % 3));
        pos.set(Math.cos(i * 2.4) * radius, velocity * age - 10 * age * age, Math.sin(i * 2.4) * radius);
        matrix.makeRotationY(i * 0.8 + age * 10).setPosition(pos.add(origin));
        particles.setMatrixAt(i, matrix);
      }
      particles.instanceMatrix.needsUpdate = true;
    },
  };
}
