import test from "node:test";
import assert from "node:assert/strict";
import { resetGraphView } from "../src/graph-controls.mjs";

test("fit graph resets the Sigma camera smoothly", () => {
  let options;
  const renderer = { getCamera: () => ({ reset: (value) => { options = value; } }) };
  assert.equal(resetGraphView(renderer), true);
  assert.deepEqual(options, { duration: 300 });
});

test("fit graph safely handles an unloaded renderer", () => {
  assert.equal(resetGraphView(null), false);
});
