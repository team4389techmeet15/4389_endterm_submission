import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import ts from "typescript";

// Checks frontend calls against the backend's tested IPC allow-list.
test("every frontend IPC method exists in the Go backend", () => {
  const source = readFileSync(new URL("../src/bridge/api.ts", import.meta.url), "utf8");
  const tree = ts.createSourceFile("api.ts", source, ts.ScriptTarget.Latest, true);
  const allowed = new Set(readFileSync(new URL("../../internal/app/testdata/api_methods.golden", import.meta.url), "utf8").trim().split(/\r?\n/));
  const calls = new Set();
  function visit(node) {
    if (ts.isCallExpression(node) && ts.isIdentifier(node.expression) && node.expression.text === "invoke") {
      const method = node.arguments[0];
      assert.ok(method && ts.isStringLiteral(method), "IPC method names must be static");
      calls.add(method.text);
    }
    ts.forEachChild(node, visit);
  }
  visit(tree);
  assert.ok(calls.size > 0, "frontend IPC calls were found");
  assert.deepEqual([...calls].filter((method) => !allowed.has(method)), []);
});
