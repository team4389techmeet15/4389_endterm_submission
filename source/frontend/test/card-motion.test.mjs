import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

const { outputFiles } = await build({ entryPoints: ["src/verity/cardMotion.ts"], bundle: true, write: false, platform: "node", format: "esm" });
const { stepCardSpring } = await import(`data:text/javascript;base64,${Buffer.from(outputFiles[0].text).toString("base64")}`);

// Compares flip positions across common refresh rates and a stalled render loop.
test("card flip stays consistent across refresh rates and bounds long frame pauses", () => {
  function simulate(hz, target, initial = Math.PI) {
    let state = { angle: initial, velocity: 0 };
    for (let i = 0; i < hz; i++) state = stepCardSpring(state, target, 1 / hz);
    return state;
  }
  const normal = simulate(60, 0);
  const fast = simulate(144, 0);
  assert.ok(Math.abs(normal.angle - fast.angle) < 0.01);
  assert.ok(Math.abs(normal.angle) < 0.08);
  const back = simulate(60, Math.PI, 0);
  assert.ok(Math.abs(Math.PI - back.angle) < 0.08);
  const state = { angle: Math.PI, velocity: 0 };
  assert.deepEqual(stepCardSpring(state, 0, 10), stepCardSpring(state, 0, 0.05));
  assert.deepEqual(stepCardSpring(state, 0, 0), state);
});
