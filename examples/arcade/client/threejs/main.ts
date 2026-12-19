import { connect } from "./generated/game.gen.ts";
import { bindScene, canvas, draw, pick } from "./scene.ts";

const button = (id: string) => document.querySelector<HTMLButtonElement>("#" + id)!;
const play = button("play");
const sun = button("sun");
const bloom = button("bloom");
const score = document.getElementById("score")!;
const tip = document.getElementById("tip")!;
const title = document.querySelector("h1")!;
const status = document.getElementById("status")!;
const feedback = document.getElementById("feedback")!;
let game: ReturnType<typeof connect> | undefined;
let scene: ReturnType<typeof bindScene> | undefined;
let notice: number;
let pending: "garden" | "flight" | undefined;
let reconnecting = false;

function wsURL() {
  return (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/ws";
}

function message(text: string) {
  clearTimeout(notice);
  feedback.textContent = text;
  notice = window.setTimeout(() => {
    feedback.textContent = "";
  }, 900);
}

function stopped() {
  scene?.dispose();
  scene = undefined;
  game = undefined;
  reconnecting = false;
  status.classList.remove("live");
  status.textContent = "Offline";
  title.textContent = "Disconnected";
  score.textContent = "";
  message("");
  tip.textContent = "Connection lost. Reconnect to start a new game.";
  document.body.classList.add("offline");
  play.textContent = "Reconnect";
  play.disabled = false;
}

async function join() {
  play.disabled = true;
  try {
    const random = crypto.getRandomValues(new Uint32Array(2)).join("-");
    game = connect({
      url: wsURL(),
      devPlayer: "guest-" + random,
      reconnect: true,
    });
    game.onStatus((state) => {
      reconnecting = state === "reconnecting";
      status.classList.toggle("live", state === "connected");
      status.textContent = reconnecting ? "Reconnecting" : state === "connected" ? "Live" : "Offline";
      play.disabled = !!pending || reconnecting;
      if (reconnecting) message("Reconnecting…");
      else if (state === "connected") message("");
    });
    game.onEnd((end) => {
      if (end.terminal) stopped();
    });
    await game.ready;
    scene = bindScene(game);
    document.body.classList.remove("offline");
    game.events.gameGate.on(({ caught }) => {
      message(caught ? "+1 ring" : "Miss");
    });
    game.playerVars.gameGarden.onChange(update);
    game.playerVars.gameFlight.onChange(update);
    play.disabled = false;
    update();
  } catch {
    stopped();
  }
}

function update() {
  if (!game) return;
  const garden = game.playerVars.gameGarden.get();
  const flight = game.playerVars.gameFlight.get();
  document.body.classList.toggle("night", !!garden);
  sun.setAttribute("aria-pressed", String(!garden));
  bloom.setAttribute("aria-pressed", String(!!garden));
  if (garden) {
    score.textContent = garden.moves + (garden.moves === 1 ? " move" : " moves");
    title.textContent = garden.bloom === 511 ? "Full bloom!" : "Night Bloom";
    tip.textContent =
      garden.bloom === 511
        ? "All nine flowers are open."
        : "Tap a flower to flip it and its neighbors. Open all nine.";
    play.textContent = "Reset garden";
  } else {
    score.textContent = flight
      ? flight.score +
        " / 8 rings   ·   " +
        (3 - flight.misses) +
        (flight.misses === 2 ? " life" : " lives")
      : "";
    title.textContent = flight?.done ? (flight.score === 8 ? "Clear skies!" : "Flight over") : "Sunskip";
    tip.textContent =
      flight && !flight.done
        ? "Steer with ← and → or tap either side."
        : "Fly through eight rings before you miss three.";
    play.textContent = flight ? "Fly again" : "Start flight";
  }
}

async function start(puzzle: boolean) {
  if (!game || pending || reconnecting) return;
  pending = puzzle ? "garden" : "flight";
  play.disabled = true;
  message("");
  try {
    await game.commands.gamePlay({ puzzle });
  } catch (error) {
    message(String(error));
  } finally {
    pending = undefined;
    play.disabled = reconnecting;
  }
}

function steer(direction: number) {
  if (!game || reconnecting || pending === "garden") return;
  if (!pending) {
    if (game.playerVars.gameGarden.has()) return;
    const flight = game.playerVars.gameFlight.get();
    if (!flight || flight.done) void start(false);
  }
  scene?.steering.submit(game.tick, { direction }).catch((error) => message(String(error)));
}

sun.onclick = () => {
  if (game?.playerVars.gameGarden.has()) void start(false);
};
bloom.onclick = () => {
  if (!game?.playerVars.gameGarden.has()) void start(true);
};
play.onclick = () => (game ? void start(game.playerVars.gameGarden.has()) : void join());
button("left").onclick = () => steer(-1);
button("right").onclick = () => steer(1);
window.addEventListener("keydown", (e) => {
  if (e.repeat) return;
  if (e.key === "ArrowLeft" || e.key === "a") steer(-1);
  if (e.key === "ArrowRight" || e.key === "d") steer(1);
});
canvas.addEventListener("pointerdown", (e) => {
  if (!game || reconnecting) return;
  const garden = game.playerVars.gameGarden.get();
  if (!garden || pending === "flight") {
    steer(e.clientX < innerWidth / 2 ? -1 : 1);
    return;
  }
  const cell = pick(e.clientX, e.clientY);
  if (cell >= 0 && garden.bloom !== 511)
    game.commands.gameTap({ cell }).catch((error) => message(String(error)));
});

function render(time: number) {
  draw(time, scene);
  requestAnimationFrame(render);
}
requestAnimationFrame(render);
void join();
