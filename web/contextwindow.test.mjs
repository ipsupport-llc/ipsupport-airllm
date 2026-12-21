// Node-native test (node --test) for the alias editor's context window
// field: tokens as the operator types them (with k/m suffixes), tokens as
// the API stores them. Runs against the real function extracted from app.js.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const src = fs.readFileSync(new URL("./static/app.js", import.meta.url), "utf8");
const m = src.match(/function parseContextWindow\(text\)[\s\S]*?\n}\n/);
assert.ok(m, "parseContextWindow function not found in app.js");
const ctx = {};
vm.createContext(ctx);
vm.runInContext(m[0] + "\nthis.parseContextWindow = parseContextWindow;", ctx);
const { parseContextWindow } = ctx;

test("parseContextWindow: empty means ask the model (0)", () => {
  assert.equal(parseContextWindow(""), 0);
  assert.equal(parseContextWindow("  "), 0);
  assert.equal(parseContextWindow(undefined), 0);
});

test("parseContextWindow: plain counts and k/m suffixes", () => {
  assert.equal(parseContextWindow("131072"), 131072);
  assert.equal(parseContextWindow("128k"), 128000);
  assert.equal(parseContextWindow("128K"), 128000);
  assert.equal(parseContextWindow("1.5m"), 1500000);
  assert.equal(parseContextWindow("131 072"), 131072);
  assert.equal(parseContextWindow("131,072"), 131072);
});

test("parseContextWindow: rejects junk and out-of-range values", () => {
  for (const bad of ["abc", "-5", "0", "12x", "200m", "1e6"]) {
    assert.throws(() => parseContextWindow(bad), /context window/, bad);
  }
});
