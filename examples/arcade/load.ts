import assert from "node:assert/strict";
import { createHistogram } from "node:perf_hooks";
import { setTimeout as wait } from "node:timers/promises";
import { parseArgs } from "node:util";
import type { ConnectOptions } from "@argus-labs/world";
import { connect } from "./client/threejs/generated/game.gen.ts";
import { startShard } from "../tools/shard.ts";

type Game = ReturnType<typeof connect>;
const solution = [0, 4, 6, 7];
const intervalMs = 200;
const startFlight = 1 + solution.length;
const roundLength = startFlight + 1 + 16;

async function act(game: Game, step: number) {
  const { gameFlight, gameGarden } = game.playerVars;
  if (step === 0 || step === startFlight) {
    await game.commands.gamePlay({ puzzle: step === 0 });
    assert.equal(gameGarden.has(), step === 0);
    assert.equal(gameFlight.has(), step !== 0);
  } else if (step <= solution.length) {
    await game.commands.gameTap({ cell: solution[step - 1] });
    assert.equal(gameGarden.get()?.moves, step);
    if (step === solution.length) assert.equal(gameGarden.get()?.bloom, 511);
  } else {
    const flight = gameFlight.get();
    assert.ok(flight);
    const direction = flight.lane === -1 ? 1 : -1;
    await game.commands.gameSteer({ direction });
    assert.equal(gameFlight.get()?.lane, flight.lane + direction);
  }
}

export async function loadArcade(players: number, seconds: number, player: (index: number) => ConnectOptions) {
  const lifetime = new AbortController();
  const limit = setTimeout(() => lifetime.abort(), (seconds + 30) * 1000);
  const latency = createHistogram();
  const joining = performance.now();
  const games: Game[] = [];
  try {
    const options = Array.from({ length: players }, (_, i) => player(i));
    for (const o of options) {
      const signal = o.signal ? AbortSignal.any([o.signal, lifetime.signal]) : lifetime.signal;
      games.push(connect({ ...o, signal, reconnect: false }));
    }
    await Promise.all(games.map((g) => g.ready));
    const start = performance.now();
    const end = start + seconds * 1000;
    async function play(game: Game, i: number) {
      assert.equal(game.tickRate, 20);
      let step = i % 2 === 0 ? 0 : startFlight;
      let next = start + (i / players) * intervalMs;
      while (next < end) {
        await wait(Math.max(0, next - performance.now()), undefined, { signal: lifetime.signal });
        const sent = performance.now();
        if (sent >= end) break;
        await act(game, step);
        const received = performance.now();
        latency.record(Math.max(1, Math.round((received - sent) * 1000)));
        step = (step + 1) % roundLength;
        const skipped = Math.max(0, Math.floor((received - next) / intervalMs));
        next += (1 + skipped) * intervalMs;
      }
    }
    await Promise.all(games.map(play));
    lifetime.signal.throwIfAborted();
    assert.ok(latency.count, "no commands completed");
    return {
      players,
      seconds,
      joinMs: Math.round(start - joining),
      commands: latency.count,
      missed: ((seconds * 1000) / intervalMs) * players - latency.count,
      latencyMs: {
        p50: latency.percentile(50) / 1000,
        p95: latency.percentile(95) / 1000,
        p99: latency.percentile(99) / 1000,
        max: latency.max / 1000,
      },
    };
  } finally {
    for (const g of games) g.close();
    clearTimeout(limit);
    lifetime.abort();
  }
}

if (import.meta.main) {
  const { values } = parseArgs({
    options: {
      players: { type: "string", default: "32" },
      seconds: { type: "string", default: "30" },
    },
  });
  const players = Number(values.players);
  const seconds = Number(values.seconds);
  if (!Number.isInteger(players) || players < 1 || players > 1024) throw new Error("Set --players to 1–1024");
  if (!Number.isInteger(seconds) || seconds < 1 || seconds > 3600) throw new Error("Set --seconds to 1–3600");
  const shard = await startShard("arcade");
  try {
    const report = await loadArcade(players, seconds, (i) => ({ url: shard.wsUrl, devPlayer: "bot-" + i }));
    process.stdout.write(JSON.stringify(report) + "\n");
  } finally {
    await shard.close();
  }
}
