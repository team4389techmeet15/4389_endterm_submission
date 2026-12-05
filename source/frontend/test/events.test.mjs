import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

// Bundle the pure helpers of the event status lines alone, without a browser.
const { outputFiles } = await build({
  entryPoints: ["src/lib/events.ts"],
  platform: "node",
  format: "esm",
  bundle: true,
  write: false,
});
const events = await import("data:text/javascript;base64," + Buffer.from(outputFiles[0].contents).toString("base64"));

const msg = (id, seq, role) => ({ id, seq, role, conversationId: "c", turnId: `t${seq}`, text: "x", status: "complete", createdAtMs: 0, updatedAtMs: 0 });
const ev = (id, afterTurnSeq, extra = {}) => ({
  id, kind: "confirmed", text: id, afterTurnSeq, followUp: "none", followUpAllowed: true, createdAtMs: 0, ...extra,
});

test("an event follows the reply of the turn it was recorded after", () => {
  // Turn 1 is seq 1 and 2, turn 3 is seq 3 and 4; a follow-up turn's user message is seq 5.
  const messages = [msg(10, 1, "user"), msg(11, 2, "assistant"), msg(12, 3, "user"), msg(13, 4, "assistant"), msg(14, 5, "user")];
  const placed = events.placeEvents(messages, [ev("early", 0), ev("a", 1), ev("b", 1), ev("c", 3), ev("late", 7)]);
  assert.deepEqual(placed.before.map((e) => e.id), ["early"]);
  assert.deepEqual(placed.after.get(11).map((e) => e.id), ["a", "b"]);
  assert.deepEqual(placed.after.get(13).map((e) => e.id), ["c"]);
  // An event after a turn whose messages are not loaded yet follows the last loaded message.
  assert.deepEqual(placed.after.get(14).map((e) => e.id), ["late"]);
  assert.equal(placed.after.has(10), false);
});

test("the follow-up button shows exactly when Go would start the turn", () => {
  const conv = { readOnly: false, activeTurn: false };
  const open = { id: "q", turnId: "t", kind: "confirm", text: "?", options: [], status: "open" };
  assert.equal(events.canFollowUp(ev("e", 1), conv, [], false), true);
  assert.equal(events.canFollowUp(ev("e", 1, { kind: "reverted" }), conv, [], false), true);
  assert.equal(events.canFollowUp(ev("e", 1, { kind: "submitted" }), conv, [], false), false);
  assert.equal(events.canFollowUp(ev("e", 1, { followUpAllowed: false }), conv, [], false), false);
  assert.equal(events.canFollowUp(ev("e", 1), { ...conv, readOnly: true }, [], false), false);
  assert.equal(events.canFollowUp(ev("e", 1), { ...conv, activeTurn: true }, [], false), false);
  assert.equal(events.canFollowUp(ev("e", 1), conv, [], true), false);
  assert.equal(events.canFollowUp(ev("e", 1), conv, [open], false), false);
  // A question shown as closed is still open in Go until the next turn starts.
  assert.equal(events.canFollowUp(ev("e", 1), conv, [{ ...open, status: "closed" }], false), false);
  assert.equal(events.canFollowUp(ev("e", 1), conv, [{ ...open, status: "answered" }], false), true);
});

test("each settlement names its button", () => {
  assert.equal(events.followUpLabel("reverted"), "Diagnose");
  assert.equal(events.followUpLabel("confirmed"), "Follow up");
  assert.equal(events.followUpLabel("approved"), null);
  assert.equal(events.eventTone("confirmed"), "success");
  assert.equal(events.eventTone("reverted"), "warning");
  assert.equal(events.eventTone("draft_created"), "neutral");
});
