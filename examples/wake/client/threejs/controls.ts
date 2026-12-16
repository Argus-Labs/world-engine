import { steer } from "./pilot.ts";
import type { stage } from "./stage.ts";

export function controls(canvas: HTMLCanvasElement, view: ReturnType<typeof stage>, enabled: () => boolean) {
  const boost = document.querySelector<HTMLButtonElement>("#boost")!;
  const keys = new Set<string>();
  let target: { id: number; x: number; y: number } | undefined;
  let power: number | undefined;
  function release() {
    keys.clear();
    power = target = undefined;
    boost.classList.remove("active");
  }

  function code(event: KeyboardEvent) {
    // Some virtual keyboards only supply a logical key.
    if (event.code && event.code !== "Unidentified") return event.code;
    if (event.key === " ") return "Space";
    if (event.key === "Shift") return "ShiftLeft";
    return event.key.length === 1 ? "Key" + event.key.toUpperCase() : event.key;
  }

  window.addEventListener("blur", release);
  document.addEventListener("visibilitychange", release);
  window.addEventListener("keydown", (event) => {
    if (!enabled() || event.altKey || event.ctrlKey || event.metaKey) return;
    if (/^(Arrow(Up|Left|Down|Right)|Key[WASD]|Space|Shift(Left|Right))$/.test(code(event))) {
      event.preventDefault();
      keys.add(code(event));
    }
  });
  window.addEventListener("keyup", (event) => keys.delete(code(event)));
  canvas.addEventListener("pointerdown", (event) => {
    if (!enabled() || target || event.button !== 0) return;
    canvas.setPointerCapture(event.pointerId);
    target = { id: event.pointerId, x: event.clientX, y: event.clientY };
  });
  canvas.addEventListener("pointermove", (event) => {
    if (event.pointerId !== target?.id) return;
    target.x = event.clientX;
    target.y = event.clientY;
  });
  canvas.addEventListener("lostpointercapture", (event) => {
    if (event.pointerId === target?.id) target = undefined;
  });
  boost.addEventListener("pointerdown", (event) => {
    if (!enabled() || power !== undefined) return;
    power = event.pointerId;
    boost.setPointerCapture(power);
    boost.classList.add("active");
  });
  boost.addEventListener("lostpointercapture", (event) => {
    if (event.pointerId !== power) return;
    power = undefined;
    boost.classList.remove("active");
  });

  const held = (...codes: string[]) => codes.some((code) => keys.has(code));
  function sample() {
    const full = power !== undefined || held("Space", "ShiftLeft", "ShiftRight");
    if (target) {
      const { x, z } = view.direction(target.x, target.y);
      if (Math.hypot(x, z) > 0.22) return steer(x, z, full);
      return steer(0, 0);
    }
    const x = +held("KeyD", "ArrowRight") - +held("KeyA", "ArrowLeft");
    const z = +held("KeyS", "ArrowDown") - +held("KeyW", "ArrowUp");
    return steer(x, z, full);
  }
  return { sample, release };
}
