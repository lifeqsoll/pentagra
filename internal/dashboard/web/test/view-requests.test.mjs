import assert from "node:assert/strict";
import test from "node:test";
import { createPanelRequests, createViewRequests } from "../src/view-requests.mjs";

test("new requests invalidate older requests for the same view", () => {
  const requests = createViewRequests();
  requests.activate("findings");
  const first = requests.begin("findings");
  const second = requests.begin("findings");

  assert.equal(first.signal.aborted, true);
  assert.equal(first.isCurrent(), false);
  assert.equal(second.isCurrent(), true);
});

test("switching views aborts pending requests and rejects stale results", () => {
  const requests = createViewRequests();
  requests.activate("timeline");
  const timeline = requests.begin("timeline");
  requests.activate("reports");
  const reports = requests.begin("reports");

  assert.equal(timeline.signal.aborted, true);
  assert.equal(timeline.isCurrent(), false);
  assert.equal(reports.signal.aborted, false);
  assert.equal(reports.isCurrent(), true);
});

test("panel requests invalidate stale and detached detail responses", () => {
  const requests = createPanelRequests();
  const panel = { isConnected: true };
  const first = requests.begin(panel);
  const second = requests.begin(panel);

  assert.equal(first.signal.aborted, true);
  assert.equal(first.isCurrent(), false);
  assert.equal(second.isCurrent(), true);
  panel.isConnected = false;
  assert.equal(second.isCurrent(), false);
});

test("panel replacement aborts in-flight evidence requests", () => {
  const requests = createPanelRequests();
  const panel = { isConnected: true };
  const request = requests.begin(panel);
  requests.invalidate(panel);

  assert.equal(request.signal.aborted, true);
  assert.equal(request.isCurrent(), false);
});

test("view teardown aborts every pending panel request", () => {
  const requests = createPanelRequests();
  const execution = requests.begin({ isConnected: true });
  const history = requests.begin({ isConnected: true });
  requests.invalidateAll();

  assert.equal(execution.signal.aborted, true);
  assert.equal(history.signal.aborted, true);
  assert.equal(execution.isCurrent(), false);
  assert.equal(history.isCurrent(), false);
});
