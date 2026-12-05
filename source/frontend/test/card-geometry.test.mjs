import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

const { outputFiles } = await build({ entryPoints: ["src/verity/metalCard.js"], bundle: true, write: false, platform: "node", format: "esm" });
const { createLogoGeometry } = await import(`data:text/javascript;base64,${Buffer.from(outputFiles[0].text).toString("base64")}`);

// Checks the actual mesh uploaded by the card renderer without requiring a display or GPU.
test("ported card logo produces finite relief geometry and normals", () => {
  const geometry = createLogoGeometry(1.02);
  try {
    assert.ok(geometry.attributes.position.count > 0);
    assert.equal(geometry.attributes.position.count, geometry.attributes.normal.count);
    assert.ok([...geometry.attributes.position.array].every(Number.isFinite));
    assert.ok([...geometry.attributes.normal.array].every(Number.isFinite));
    geometry.computeBoundingBox();
    const box = geometry.boundingBox;
    assert.ok((box.max.x - box.min.x) / (box.max.y - box.min.y) > 1.4, "the current logo has a wide silhouette");
    assert.ok(box.max.y - box.min.y > 0.9);
    assert.ok(box.max.z > box.min.z, "logo has physical relief");
  } finally {
    geometry.dispose();
  }
});
