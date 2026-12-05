import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import test from "node:test";

const referenceDir = process.env.VERITY_REFERENCE_DIR;
const css = readFileSync(new URL("../src/styles/verity.css", import.meta.url), "utf8");

const FONT_FILES = ["archivo-latin.woff2", "archivo-latin-ext.woff2", "archivo-latin-italic.woff2"];

const squash = (text) => text.replace(/\s+/g, " ").trim();

// Reads the reference <style> text with its data: URLs replaced by the bundled file names.
function referenceStyle(dir) {
  const html = readFileSync(join(dir, "index.html"), "utf8");
  const style = /<style>([\s\S]*?)<\/style>/.exec(html);
  assert.ok(style, "reference has a <style> element");
  let fonts = 0;
  return style[1]
    .replace(/url\(data:font\/woff2;base64,[A-Za-z0-9+/=]+\)/g, () => `url(../assets/fonts/${FONT_FILES[fonts++]})`)
    .replace(/url\("data:image\/svg\+xml,[^"]*"\)/g, 'url("../assets/check.svg")');
}

test("verity.css equals the reference style with bundled assets", { skip: !referenceDir }, () => {
  assert.equal(squash(css), squash(referenceStyle(referenceDir)));
});

test("verity.css holds no data: URL", () => {
  assert.equal(css.includes("data:"), false);
});
