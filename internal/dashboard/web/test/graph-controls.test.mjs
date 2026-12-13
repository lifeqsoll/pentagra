import test from "node:test";
import assert from "node:assert/strict";
import { minimapPoints, resetGraphView } from "../src/graph-controls.mjs";

test("fit graph resets the Sigma camera smoothly", () => {
  let options;
  const renderer = { getCamera: () => ({ reset: (value) => { options = value; } }) };
  assert.equal(resetGraphView(renderer), true);
  assert.deepEqual(options, { duration: 300 });
});

test("fit graph safely handles an unloaded renderer", () => {
  assert.equal(resetGraphView(null), false);
});

test("large graph minimap indexes node types without rescanning the node list", () => {
  const count = 50_000;
  const nodes = Array.from({ length: count }, (_, index) => ({
    id: `node-${index}`,
    type: index % 2 === 0 ? "asset" : "evidence",
  }));
  nodes.find = () => {
    throw new Error("minimap must not linearly search the node list for each point");
  };
  const positions = new Map(Array.from({ length: count }, (_, index) => [
    `node-${index}`,
    { x: index, y: index === 0 ? 0 : -index },
  ]));

  const points = minimapPoints(nodes, positions);

  assert.equal(points.length, count);
  assert.deepEqual(points[0], { id: "node-0", point: { x: 0, y: 0 }, type: "asset" });
  assert.deepEqual(points.at(-1), { id: "node-49999", point: { x: 49999, y: -49999 }, type: "evidence" });
});
