import { connect } from "./game.gen.ts";
import { canvas, draw, pick } from "./scene.ts";

const button = (id: string) => document.querySelector<HTMLButtonElement>("#" + id)!;
const play = button("play");
const sun = button("sun");
const bloom = button("bloom");
const score = document.getElementById("score")!;
const tip = document.getElementById("tip")!;
const title = document.querySelector("h1")!;
const status = document.getElementById("status")!;
const feedback = document.getElementById("feedback")!;
let game: Awaited<ReturnType<typeof connect>> | undefined;
let notice: number;
let pending = false;

function message(text: string) {
  clearTimeout(notice);
  feedback.textContent = text;
  notice = window.setTimeout(() => {
    feedback.textContent = "";
  }, 900);
}

function stopped() {
  game = undefined;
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
    game = await connect({ devPlayer: "guest-" + random });
    document.body.classList.remove("offline");
    game.closed.then((error) => {
      if (error) stopped();
    });
    game.events.Gate(({ Caught }) => {
      message(Caught ? "+1 ring" : "Miss");
      update();
    });
    status.classList.add("live");
    status.textContent = "Live";
    play.disabled = false;
    update();
  } catch {
    stopped();
  }
}

function update() {
  if (!game) return;
  const garden = game.tables.Garden.first();
  const flight = game.tables.Flight.first();
  document.body.classList.toggle("night", !!garden);
  sun.setAttribute("aria-pressed", String(!garden));
  bloom.setAttribute("aria-pressed", String(!!garden));
  if (garden) {
    score.textContent = garden.Moves + (garden.Moves === 1 ? " move" : " moves");
    title.textContent = garden.Bloom === 511 ? "Full bloom!" : "Night Bloom";
    tip.textContent =
      garden.Bloom === 511
        ? "All nine flowers are open."
        : "Tap a flower to flip it and its neighbors. Open all nine.";
    play.textContent = "Reset garden";
  } else {
    score.textContent = flight
      ? flight.Score +
        " / 8 rings   ·   " +
        (3 - flight.Misses) +
        (flight.Misses === 2 ? " life" : " lives")
      : "";
    title.textContent = flight?.Done ? (flight.Score === 8 ? "Clear skies!" : "Flight over") : "Sunskip";
    tip.textContent =
      flight && !flight.Done
        ? "Steer with ← and → or tap either side."
        : "Fly through eight rings before you miss three.";
    play.textContent = flight ? "Fly again" : "Start flight";
  }
}

async function start(puzzle: boolean) {
  if (!game || pending) return;
  pending = true;
  play.disabled = true;
  message("");
  try {
    await game.commands.Play({ Puzzle: puzzle });
    update();
  } catch (error) {
    message(String(error));
  } finally {
    pending = false;
    play.disabled = false;
  }
}

async function steer(Direction: number) {
  if (pending || !game) return;
  const flight = game.tables.Flight.first();
  if (!flight || flight.Done) await start(false);
  if (game?.tables.Flight.first()?.Done === false)
    game.commands.Steer({ Direction }).catch((error) => message(String(error)));
}

sun.onclick = () => {
  if (game?.tables.Garden.size) void start(false);
};
bloom.onclick = () => {
  if (!game?.tables.Garden.size) void start(true);
};
play.onclick = () => (game ? void start(!!game.tables.Garden.size) : void join());
button("left").onclick = () => steer(-1);
button("right").onclick = () => steer(1);
window.addEventListener("keydown", (e) => {
  if (e.repeat || game?.tables.Garden.size) return;
  if (e.key === "ArrowLeft" || e.key === "a") steer(-1);
  if (e.key === "ArrowRight" || e.key === "d") steer(1);
});
canvas.addEventListener("pointerdown", (e) => {
  if (!game) return;
  const garden = game.tables.Garden.first();
  if (!garden) {
    steer(e.clientX < innerWidth / 2 ? -1 : 1);
    return;
  }
  const Cell = pick(e.clientX, e.clientY);
  if (Cell >= 0 && garden.Bloom !== 511)
    game.commands
      .Tap({ Cell })
      .then(update)
      .catch((error) => message(String(error)));
});

function render(time: number) {
  const garden = game?.tables.Garden.first();
  const flight = game?.tables.Flight.first();

  draw(time, garden, flight);
  requestAnimationFrame(render);
}
requestAnimationFrame(render);
void join();
