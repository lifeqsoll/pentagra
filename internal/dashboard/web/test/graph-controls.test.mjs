import test from "node:test";
import assert from "node:assert/strict";
import { filteredGraphNodePage, graphPresentation, graphStatusMessage, minimapPoints, resetGraphView, summarizeInfrastructure } from "../src/graph-controls.mjs";

test("infrastructure map uses a summary instead of rendering Sigma in a hidden graph canvas", () => {
  assert.equal(graphPresentation("infrastructure"), "summary");
  assert.equal(graphPresentation("graph"), "interactive");
  assert.equal(graphPresentation("overview"), "none");
});

test("infrastructure summary groups saved entities and keeps relationship counts", () => {
  assert.deepEqual(summarizeInfrastructure(
    [
      { id: "host-1", type: "host" },
      { id: "service-1", type: "service" },
      { id: "host-2", type: "host" },
    ],
    [{ id: "edge-1" }, { id: "edge-2" }],
  ), {
    entityCount: 3,
    relationshipCount: 2,
    truncated: false,
    groups: [{ type: "host", count: 2 }, { type: "service", count: 1 }],
  });
});

test("empty infrastructure summary reports no synthetic entities or relationships", () => {
  assert.deepEqual(summarizeInfrastructure([], []), {
    entityCount: 0,
    relationshipCount: 0,
    truncated: false,
    groups: [],
  });
});

test("infrastructure summary identifies a capped graph response as incomplete", () => {
  assert.deepEqual(summarizeInfrastructure(
    [{ id: "host-1", type: "host" }],
    [],
    true,
  ), {
    entityCount: 1,
    relationshipCount: 0,
    groups: [{ type: "host", count: 1 }],
    truncated: true,
  });
});

test("infrastructure map exposes loading and failure text in its visible panel", () => {
  assert.equal(graphStatusMessage("infrastructure", "loading"), "Loading infrastructure map…");
  assert.equal(graphStatusMessage("infrastructure", "failed", "local fixture unavailable"), "Infrastructure data could not be loaded: local fixture unavailable");
});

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

test("keyboard graph browser filters and clamps paged results", () => {
  const nodes = [
    { id: "asset-1", type: "asset", label: "Internal API" },
    { id: "finding-1", type: "finding", label: "Public API exposure" },
    { id: "finding-2", type: "finding", label: "Internal API metadata" },
  ];

  const page = filteredGraphNodePage(nodes, { query: "INTERNAL", type: "finding", page: 5, pageSize: 1 });

  assert.deepEqual(page.items.map(({ id }) => id), ["finding-2"]);
  assert.equal(page.total, 1);
  assert.equal(page.page, 0);
  assert.equal(page.pageCount, 1);
});

test("keyboard graph browser pages large synthetic node sets without rendering all nodes", () => {
  const nodes = Array.from({ length: 50_000 }, (_, index) => ({
    id: `node-${index}`,
    type: index % 2 === 0 ? "asset" : "evidence",
    label: `Synthetic node ${index}`,
  }));

  const page = filteredGraphNodePage(nodes, { type: "asset", page: 2, pageSize: 100 });

  assert.equal(page.total, 25_000);
  assert.equal(page.page, 2);
  assert.equal(page.pageCount, 250);
  assert.equal(page.items.length, 100);
  assert.equal(page.items[0].id, "node-400");
  assert.equal(page.items.at(-1).id, "node-598");
});
