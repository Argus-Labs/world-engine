import "./style.css";
import { connect } from "./generated/game.gen.ts";
import { controls } from "./controls.ts";
import { colors } from "./models.ts";
import type { Course, Game, Skiff } from "./pilot.ts";
import { stage } from "./stage.ts";

const element = (id: string) => document.getElementById(id)!;
const button = (id: string) => element(id) as HTMLButtonElement;
const canvas = element("water") as HTMLCanvasElement;
const play = button("play");
const again = button("again");
const link = button("link");
const status = link.querySelector("span")!;
const stats = element("stats");
const details = stats.querySelector("pre")!;
const hud = element("hud");
const start = element("start");
const finish = element("finish");
const notice = element("notice");
const time = element("time");
const score = element("score");
const marks = element("marks");
const bar = element("bar");
const crew = element("crew");
const pointer = element("pointer");

function wsURL() {
  return (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/ws";
}

function toggleNetwork() {
  stats.hidden = !stats.hidden;
  link.setAttribute("aria-expanded", String(!stats.hidden));
}
link.addEventListener("click", toggleNetwork);
window.addEventListener("keydown", (e) => {
  if ((e.code === "KeyN" || e.key.toUpperCase() === "N") && !e.repeat && !e.ctrlKey && !e.metaKey) toggleNetwork();
});

function clock(ticks: bigint, rate: number) {
  const s = Math.max(0, Math.ceil(Number(ticks) / rate));
  return Math.floor(s / 60) + ":" + String(s % 60).padStart(2, "0");
}

function scoreboard(game: Game) {
  let last = "";
  return (race: Course, me: Skiff) => {
    const team = Array.from(game.maps.gameSkiff.values()).sort((a, b) => a.seat - b.seat);
    const key = [race.round, race.reached, me.seat, ...team.map((b) => b.seat + ":" + b.score)].join("-");
    if (key === last) return;
    last = key;
    score.textContent = race.reached + " / " + race.goal;
    marks.replaceChildren(
      ...Array.from({ length: race.goal }, (_, i) => {
        const marker = document.createElement("i");
        marker.classList.toggle("filled", i < race.reached);
        return marker;
      }),
    );
    crew.replaceChildren(
      ...team.map((boat) => {
        const row = document.createElement("span");
        const dot = document.createElement("i");
        dot.style.setProperty("--boat", "#" + colors[boat.seat].toString(16).padStart(6, "0"));
        const total = document.createElement("b");
        total.textContent = String(boat.score);
        row.append(dot, boat.seat === me.seat ? "You" : "Pilot " + (boat.seat + 1), total);
        return row;
      }),
    );
  };
}

function indicate(x: number, y: number) {
  pointer.hidden = Math.abs(x) < 0.93 && Math.abs(y) < 0.86;
  if (pointer.hidden) return;
  const scale = Math.max(Math.abs(x) / 0.83, Math.abs(y) / 0.68);
  pointer.style.left = 50 + (50 * x) / scale + "%";
  pointer.style.top = 50 - (50 * y) / scale + "%";
  pointer.style.transform = "translate(-50%,-50%) rotate(" + Math.atan2(-y * innerHeight, x * innerWidth) + "rad)";
}

function offline(error: unknown) {
  console.error(error);
  hud.hidden = finish.hidden = stats.hidden = true;
  start.hidden = false;
  status.textContent = "Offline";
  link.classList.remove("online");
  element("intro").textContent = "The course is unavailable. Check your connection and try again.";
  play.disabled = false;
  play.textContent = "Reload";
  play.onclick = () => location.reload();
}

async function run() {
  let online = false;
  let active = false;
  let joining = false;
  let claiming = false;
  let clearControls: (() => void) | undefined;
  let resolveClosed!: (err?: Error) => void;
  const closed = new Promise<Error | undefined>((r) => {
    resolveClosed = r;
  });

  const game = connect({
    url: wsURL(),
    devPlayer: "skipper-" + crypto.getRandomValues(new Uint32Array(1))[0],
    reconnect: true,
  });
  game.onStatus((state) => {
    online = state === "connected";
    status.textContent = status.title = online ? "Connected" : "Reconnecting…";
    link.classList.toggle("online", online);
    if (!online) clearControls?.();
  });
  game.onEnd((end) => {
    if (end.terminal) resolveClosed(new Error(end.message || end.kind));
  });
  await game.ready;

  const view = stage(canvas, game);
  const { driver } = view;
  const board = scoreboard(game);
  const course = () => game.vars.gameCourse.get()!;
  const playing = () => online && active && !joining && course().finished === 0n;
  const input = controls(canvas, view, playing);
  clearControls = input.release;
  let until = 0;
  function flash(message: string) {
    notice.textContent = notice.title = message;
    until = performance.now() + 1600;
  }

  game.events.gamePickup.on((event) => {
    if (!active) return;
    view.collect(event.x, event.z);
    const name = event.seat === driver.state?.seat ? "You" : "Pilot " + (event.seat + 1);
    flash(name + " reached beacon " + event.gate);
  });
  game.events.gameFinish.on(() => {
    if (!active) return;
    input.release();
  });

  async function join() {
    if (joining || !online) return;
    joining = play.disabled = true;
    play.textContent = "Joining…";
    try {
      await game.commands.gameJoin({});
      active = start.hidden = true;
      flash(
        innerWidth < 800 || matchMedia("(pointer: coarse)").matches
          ? "Hold and drag to steer"
          : "Follow the gold beacon",
      );
    } catch (error) {
      active = start.hidden = false;
      finish.hidden = hud.hidden = true;
      element("intro").textContent = String(error).includes("all boats")
        ? "All four boats are sailing. Try again when a seat opens."
        : "Couldn’t join the crew. Please try again.";
    } finally {
      joining = play.disabled = false;
      play.textContent = "Set sail";
    }
  }
  play.onclick = join;
  play.disabled = false;
  play.textContent = "Set sail";
  again.onclick = async () => {
    again.disabled = true;
    try {
      await game.commands.gameAgain({ round: course().round });
    } catch {
      again.textContent = "Try again";
    } finally {
      again.disabled = false;
    }
  };

  async function claim(race: Course) {
    claiming = true;
    try {
      await game.commands.gameCollect({ round: race.round, gate: race.reached, viewed: game.tick });
    } catch {
      // Another boat may win the gate, or it may drift out of reach before the command arrives.
    } finally {
      claiming = false;
    }
  }

  let last = performance.now(),
    nextUpdate = 0;
  function frame(now: number) {
    const dt = Math.max(0, now - last) / 1000;
    last = now;
    if (active && !game.playerVars.gameHelm.has()) void join();
    const race = course();
    const boat = driver.state;
    const steering = playing() && game.playerVars.gameHelm.has() ? input.sample() : undefined;
    const idle =
      !steering?.x &&
      !steering?.z &&
      (!boat || (boat.vx === 0 && boat.vz === 0 && !boat.boosting && boat.charge === 100));
    const me = driver.advance(dt, idle ? undefined : steering);
    view.draw(Math.min(0.1, dt), active);
    if (active && me) {
      const done = race.finished !== 0n;
      if (done && finish.hidden) {
        input.release();
        element("result").textContent = race.reached === race.goal ? "You won!" : "Time’s up";
        const left = clock(race.deadline - race.finished, game.tickRate);
        element("summary").textContent =
          "Your crew reached " +
          race.reached +
          " of " +
          race.goal +
          " beacons with " +
          left +
          " left. You collected " +
          me.score +
          ".";
        again.textContent = "Race again";
      }
      hud.hidden = done;
      finish.hidden = !done;
      if (!done) {
        if (online && !claiming && Math.hypot(race.x - me.x, race.z - me.z) < 160) void claim(race);
        const { x, y } = view.destination();
        indicate(x, y);
        bar.style.transform = "scaleX(" + me.charge / 100 + ")";
        if (now > until && notice.textContent) notice.textContent = notice.title = "";
        const left = race.deadline - game.clock.estimatedTick;
        const text = clock(left, game.tickRate);
        if (text !== time.textContent) time.textContent = text;
        time.classList.toggle("hurry", left <= BigInt(game.tickRate * 10));
        board(race, me);
      }
    }
    if (now >= nextUpdate) {
      nextUpdate = now + 150;
      const latency = Math.round(game.clock.commandLatencyMs);
      if (online) {
        const message = latency ? latency + " ms" : "Connected";
        if (message !== status.textContent) status.textContent = status.title = message;
      }
      if (!stats.hidden) {
        const remote = me && driver.entity !== undefined ? game.maps.gameSkiff.get(driver.entity) : undefined;
        details.textContent = [
          "Server tick  " + game.tick,
          "Est. tick    " + game.clock.estimatedTick,
          "Command      " + latency + " ms",
          "Jitter       " + Math.round(game.clock.jitterMs) + " ms",
          "In flight    " + game.pendingCommands,
          "Unconfirmed  " + driver.pending,
          "Through      " + driver.confirmed,
          ...(me && remote
            ? [
                "Predicted    " + me.x + ", " + me.z,
                "Server       " + remote.x + ", " + remote.z,
                "Beacon       " + race.x + ", " + race.z,
              ]
            : []),
        ].join("\n");
      }
    }
  }
  view.renderer.setAnimationLoop(frame);
  window.addEventListener("pagehide", (event) => {
    if (!event.persisted) game.close();
  });
  const reason = await closed;
  view.renderer.setAnimationLoop(null);
  view.dispose();
  if (reason) offline(reason);
}
run().catch(offline);
