import { test } from "node:test";
import assert from "node:assert/strict";
import { disableWorkers } from "../src/railgun_threads";

class FakeWorker {}

// A page inherits Worker from its prototype; the own property must hide it.
test("disableWorkers hides an inherited Worker", () => {
  const proto = { Worker: FakeWorker };
  const g = Object.create(proto) as { Worker?: unknown };
  assert.equal(g.Worker, FakeWorker);
  disableWorkers(g);
  assert.equal(g.Worker, undefined);
  assert.ok(!(g as { Worker?: unknown }).Worker, "ffjavascript checks !globalThis?.Worker");
  assert.equal(proto.Worker, FakeWorker, "the prototype itself is left alone");
});

test("disableWorkers hides an own Worker", () => {
  const g: { Worker?: unknown } = { Worker: FakeWorker };
  disableWorkers(g);
  assert.equal(g.Worker, undefined);
});
