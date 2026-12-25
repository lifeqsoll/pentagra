import Graph from "graphology";
import { mountMap, icon } from "./topology.mjs";
import { createSample } from "./sample.mjs";

const sample = typeof PAGES !== "undefined" && PAGES ? createSample() : null;
let disposeMap;
const sampleViews = ["overview","infrastructure","findings","evidence","timeline"];
import Sigma from "sigma";
import { formatAttemptOutcome, formatCheckOutcome, formatCoverageSummary, formatExecutionFailure, formatLimitations, formatModulePhaseOutcome, formatProcessOutcome, formatReportSchemaVersion, formatScopeSummary, formatToolVersions } from "./execution-details.mjs";
import { filteredGraphNodePage, graphPresentation, graphStatusMessage, minimapPoints, resetGraphView } from "./graph-controls.mjs";
import { confidenceDetails, evidenceDetails, findingDetails } from "./evidence-details.mjs";
import { noteDeleteRequest, noteSaveRequest } from "./note-request.mjs";
import { attachmentDigestLabel } from "./attachment-label.mjs";
import { applyForCurrentNoteSelection, flushNoteBeforeSwitch, isCurrentNoteSelection, runSerializedNoteSave } from "./note-lifecycle.mjs";
import { createPanelRequests, createViewRequests } from "./view-requests.mjs";

const $ = (selector) => document.querySelector(selector);
const state = { session: "", csrf: "", note: null, notes: [], noteSelection: 0, noteRevision: 0, noteDirty: false, noteSavePromise: null, graph: null, renderer: null, nodes: [], edges: [], edgesByID: new Map(), graphTruncated: false, selected: "", moving: "", graphNodePage: 0, saveTimer: 0, reports: [], reportListRequest: 0, reportPreviewRequest: 0, compareRequest: 0, activeView: "overview", viewRequests: createViewRequests(), panelRequests: createPanelRequests() };
const palette = { domain: "#69d8c6", subdomain: "#69d8c6", ip: "#79a9ff", ip_address: "#79a9ff", host: "#71d8a5", server: "#71d8a5", service: "#eebd73", port: "#eebd73", finding: "#ff758b", evidence: "#b9a4ff", note: "#ef91c9", certificate: "#6bc7ed", container: "#8da3b3", default: "#99aabd" };

function toast(message, isError = false) {
  const target = $("#toast");
  target.textContent = message;
  target.classList.toggle("error", isError);
  target.classList.add("visible");
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => target.classList.remove("visible"), 2800);
}

async function api(path, options = {}) {
  if (sample) return sample(path);
  const headers = new Headers(options.headers || {});
  if (state.session) headers.set("Authorization", `Bearer ${state.session}`);
  headers.set("Accept", "application/json");
  const method = (options.method || "GET").toUpperCase();
  if (options.body !== undefined && !headers.has("Content-Type")) headers.set("Content-Type", "application/json");
  if (!["GET", "HEAD", "OPTIONS"].includes(method)) headers.set("X-CSRF-Token", state.csrf);
  const response = await fetch(path, { ...options, headers, credentials: "omit", cache: "no-store" });
  if (!response.ok) {
    if (response.status === 401) {
      state.session = ""; state.csrf = "";
      try { sessionStorage.removeItem("pentagra-session"); } catch {}
    }
    const payload = await response.json().catch(() => ({}));
    throw new Error(payload.error || `Request failed (${response.status})`);
  }
  if (response.status === 204) return null;
  return response.json();
}

async function authenticatedFetch(path, options = {}) {
  const headers = new Headers(options.headers || {});
  if (state.session) headers.set("Authorization", `Bearer ${state.session}`);
  const response = await fetch(path, { ...options, headers, credentials: "omit", cache: "no-store" });
  if (response.status === 401) {
    state.session = ""; state.csrf = "";
    try { sessionStorage.removeItem("pentagra-session"); } catch {}
  }
  return response;
}

function nodeColor(type) { return palette[String(type || "").toLowerCase()] || palette.default; }
function number(value) { return new Intl.NumberFormat().format(Number(value || 0)); }
function addText(parent, tag, value, className = "") {
  const item = document.createElement(tag);
  if (className) item.className = className;
  item.textContent = value == null ? "" : String(value);
  parent.append(item);
  return item;
}

function setView(view, reloadGraph = true) {
  const supported = ["overview", "infrastructure", "graph", "findings", "notes", "evidence", "scans", "timeline", "reports"];
  if (sample && !sampleViews.includes(view)) view = "infrastructure";
  if (!supported.includes(view)) view = "overview";
  disposeMap?.();
  disposeMap = null;
  $("#updated-at").hidden = view !== "overview";
  const previousView = state.activeView;
  if (view !== "reports") {
    state.reportListRequest += 1;
    state.reportPreviewRequest += 1;
    state.compareRequest += 1;
  }
  if (previousView !== view) {
    const details = $("#details");
    state.panelRequests.invalidateAll();
    if (details.hasAttribute("aria-busy")) {
      details.removeAttribute("aria-busy");
      renderEmptyGraphDetails();
    }
  }
  state.activeView = view;
  state.viewRequests.activate(view);
  document.querySelectorAll(".view").forEach((section) => { section.hidden = section.id !== `view-${view}`; });
  document.querySelectorAll(".nav-item").forEach((button) => {
    const active = button.dataset.view === view;
    button.classList.toggle("active", active);
    if (active) button.setAttribute("aria-current", "page");
    else button.removeAttribute("aria-current");
  });
  const titles = { overview: "Overview", infrastructure: "Infrastructure map", graph: "Knowledge graph", findings: "Findings", notes: "Notes", evidence: "Evidence", scans: "Scan history", timeline: "Audit timeline", reports: "Reports" };
  $("#page-title").textContent = titles[view];
  const query = new URLSearchParams(location.search);
  query.set("view", view);
  history.replaceState(null, "", `${location.pathname}?${query.toString()}`);
  if (view === "overview") loadOverview();
  if ((view === "graph" || view === "infrastructure") && reloadGraph) loadGraph();
  if (view === "scans") loadScans();
  if (view === "timeline") loadTimeline();
  if (view === "findings") loadFindings();
  if (view === "evidence") loadEvidence();
  if (view === "notes") {
    loadNotes();
    if (previousView !== "notes" && state.note) void loadNoteHistory(state.note, state.noteSelection);
  }
  if (view === "reports") loadReports();
}

async function loadOverview() {
  const request = state.viewRequests.begin("overview");
  const grid = $("#kpis");
  const recent = $("#recent-scans");
  const severity = $("#severity-summary");
  grid.setAttribute("aria-busy", "true");
  recent.setAttribute("aria-busy", "true");
  severity.setAttribute("aria-busy", "true");
  grid.replaceChildren(); addText(grid, "p", "Loading workspace overview…", "muted");
  recent.replaceChildren(); addText(recent, "p", "Loading saved audits…", "muted");
  try {
    const data = await api("/api/overview", { signal: request.signal });
    if (!request.isCurrent()) return;
    const kpis = [
      ["Assets", data.assets, "Recorded graph entities"], ["Domains", data.domains, "Domains and subdomains"],
      ["IP addresses", data.ips, "Resolved or observed"], ["Hosts", data.hosts, "Systems in audit data"],
      ["Services", data.services, "Ports and services"], ["Management panels", data.panels, "Detected candidates"],
      ["VPN / proxy nodes", data.vpn_nodes, "Observed components"], ["Findings", data.findings, "Evidence-backed results"],
    ];
    grid.replaceChildren();
    for (const [label, value] of kpis) {
      if (value == null) continue;
      const card = document.createElement("article"); card.className = "kpi";
      addText(card, "div", label, "kpi-label"); addText(card, "div", number(value), "kpi-value"); grid.append(card);
    }
    const scans = Array.isArray(data.recent_scans) ? data.recent_scans : [];
    recent.replaceChildren();
    if (!scans.length) addText(recent, "p", "No scans have been saved yet.", "muted");
    for (const scan of scans) {
      const row = document.createElement("div"); row.className = "scan-row";
      const targets = Array.isArray(scan.targets) ? scan.targets.join(", ") : "Targets unavailable";
      const started = scan.started_at ? new Date(scan.started_at).toLocaleString() : "Time unknown";
      const profile = scan.profile || "Profile unavailable";
      const status = scan.status || "unknown";
      const detail = document.createElement("div"); addText(detail, "strong", scan.engagement || "Engagement unavailable"); addText(detail, "small", `${profile} · ${targets} · ${started}`); row.append(detail);
      addText(row, "span", status, `badge ${status}`); recent.append(row);
    }
    severity.replaceChildren();
    const levels = ["critical", "high", "medium", "low", "info"];
    const bySeverity = data.by_severity && typeof data.by_severity === "object" ? data.by_severity : {};
    const max = Math.max(1, ...levels.map((level) => Number(bySeverity[level] || 0)));
    for (const level of levels) {
      const count = Number(bySeverity[level] || 0); const row = document.createElement("div"); row.className = `severity-row ${level}`;
      addText(row, "span", level); const track = document.createElement("div"); track.className = "severity-track"; const fill = document.createElement("div"); fill.className = "severity-fill"; fill.style.width = `${count / max * 100}%`; track.append(fill); row.append(track); addText(row, "span", number(count)); severity.append(row);
    }
    $("#updated-at").textContent = data.updated_at ? `Updated ${new Date(data.updated_at).toLocaleTimeString()}` : "Update time unknown";
    grid.removeAttribute("aria-busy"); recent.removeAttribute("aria-busy"); severity.removeAttribute("aria-busy");
  } catch (error) {
    if (!request.isCurrent()) return;
    grid.replaceChildren(); addText(grid, "p", `Overview could not be loaded: ${error.message}`, "muted");
    recent.replaceChildren(); addText(recent, "p", `Saved audits could not be loaded: ${error.message}`, "muted");
    severity.replaceChildren();
    grid.removeAttribute("aria-busy"); recent.removeAttribute("aria-busy"); severity.removeAttribute("aria-busy");
    toast(error.message, true);
  }
}

function graphLayout(nodes) {
  const groups = new Map();
  for (const node of nodes) { const key = node.type || "other"; if (!groups.has(key)) groups.set(key, []); groups.get(key).push(node); }
  const ordered = [...groups.entries()].sort(([left], [right]) => left.localeCompare(right));
  const result = new Map();
  ordered.forEach(([type, members], groupIndex) => {
    const groupAngle = 2 * Math.PI * groupIndex / Math.max(1, ordered.length);
    const groupRadius = ordered.length < 2 ? 0 : Math.min(3.4, 0.9 + ordered.length * 0.11);
    members.sort((a, b) => a.label.localeCompare(b.label));
    members.forEach((node, index) => {
      const angle = 2 * Math.PI * index / Math.max(1, members.length);
      const localRadius = Math.max(0.5, Math.sqrt(members.length) * 0.36);
      result.set(node.id, { x: Math.cos(groupAngle) * groupRadius + Math.cos(angle) * localRadius, y: Math.sin(groupAngle) * groupRadius + Math.sin(angle) * localRadius, group: type });
    });
  });
  return result;
}

function renderLegend(nodes) {
  const legend = $("#graph-legend"); legend.replaceChildren();
  const counts = new Map();
  for (const node of nodes) counts.set(node.type, (counts.get(node.type) || 0) + 1);
  for (const [type, count] of [...counts].sort(([a], [b]) => a.localeCompare(b))) {
    const item = document.createElement("span"); item.className = "legend-item"; const dot = document.createElement("i"); dot.style.backgroundColor = nodeColor(type); item.append(dot); item.append(document.createTextNode(`${type} ${count}`)); legend.append(item);
  }
  const select = $("#type-filter"); const selected = select.value; select.replaceChildren(new Option("All node types", ""));
  for (const type of [...counts.keys()].sort()) select.add(new Option(type, type));
  select.value = counts.has(selected) ? selected : "";
}

function renderAccessibleGraphNodes() {
  const list = $("#graph-accessible-list");
  const status = $("#graph-list-status");
  if (!list || !status) return;
  const page = filteredGraphNodePage(state.nodes, {
    query: $("#graph-search").value,
    type: $("#type-filter").value,
    page: state.graphNodePage,
    pageSize: 100,
  });
  state.graphNodePage = page.page;
  list.replaceChildren();
  for (const node of page.items) {
    const item = document.createElement("li");
    const button = addText(item, "button", `${node.type || "entity"}: ${node.label || node.id}`);
    button.type = "button";
    button.addEventListener("click", () => showNodeDetails(node.id));
    list.append(item);
  }
  status.textContent = page.total
    ? `Showing ${page.page * 100 + 1}–${page.page * 100 + page.items.length} of ${number(page.total)} matching graph entities.`
    : "No graph entities match the current filters.";
  $("#graph-list-previous").disabled = page.page === 0;
  $("#graph-list-next").disabled = page.page + 1 >= page.pageCount;
}

function graphReducer(nodeKey, attributes) {
  const attrs = { ...attributes };
  const query = $("#graph-search").value.trim().toLowerCase();
  const type = $("#type-filter").value;
  if (type && attrs.type !== type) attrs.hidden = true;
  if (query && !String(attrs.label).toLowerCase().includes(query)) { attrs.color = "#3b4651"; attrs.label = ""; }
  if (state.selected && nodeKey !== state.selected && !state.graph?.hasEdge(state.selected, nodeKey) && !state.graph?.hasEdge(nodeKey, state.selected)) attrs.color = "#2e3943";
  if (nodeKey === state.selected) { attrs.color = "#ffffff"; attrs.size = Math.max(attrs.size || 4, 7); }
  return attrs;
}

function renderEmptyGraphDetails() {
  const panel = $("#details");
  panel.replaceChildren();
  addText(panel, "div", "⌖", "empty-icon");
  addText(panel, "h2", "Select a node or edge");
  addText(panel, "p", "Details, provenance, relationships, and linked evidence will appear here.");
}

function showNodeDetails(id) {
  const node = state.nodes.find((item) => item.id === id); if (!node) return;
  state.selected = id; if (state.renderer) state.renderer.refresh();
  const panel = $("#details"); state.panelRequests.invalidate(panel); panel.removeAttribute("aria-busy"); panel.replaceChildren();
  addText(panel, "div", node.type, "detail-type"); addText(panel, "div", node.label, "detail-title");
  const fields = [["Severity", node.severity], ["CVSS", node.cvss], ["Source tool", node.source_tool], ["First seen", node.first_seen], ["Last seen", node.last_seen], ...confidenceDetails(node)];
  if (node.scan_id) fields.push(["Scan", node.scan_id]);
  for (const [key, value] of Object.entries(node.metadata || {})) fields.push([key.replaceAll("_", " "), Array.isArray(value) ? value.join(", ") : typeof value === "object" && value !== null ? JSON.stringify(value) : value]);
  const grid = document.createElement("div"); grid.className = "detail-grid";
  for (const [label, value] of fields) { if (value === undefined || value === null || value === "") continue; const item = document.createElement("div"); item.className = "detail-field"; addText(item, "small", label); addText(item, "div", value); grid.append(item); }
  panel.append(grid);
  const adjacent = state.graph?.neighbors(id) || [];
  if (adjacent.length) {
    addText(panel, "h3", "Connected nodes", "eyebrow"); const list = document.createElement("div"); list.className = "neighbor-list";
    for (const neighborID of adjacent.slice(0, 50)) { const neighbor = state.nodes.find((item) => item.id === neighborID); if (!neighbor) continue; const button = addText(list, "button", `${neighbor.type}: ${neighbor.label}`, "neighbor-button"); button.type = "button"; button.addEventListener("click", () => showNodeDetails(neighborID)); }
    panel.append(list);
  }
  const evidenceIDs = new Set();
  for (const edge of state.edges) if ((edge.source === id || edge.target === id) && edge.evidence_id) evidenceIDs.add(edge.evidence_id);
  if (Array.isArray(node.metadata?.evidence_ids)) for (const evidenceID of node.metadata.evidence_ids) evidenceIDs.add(evidenceID);
  if (evidenceIDs.size) {
    addText(panel, "h3", "Evidence", "eyebrow"); const list = document.createElement("div"); list.className = "neighbor-list";
    for (const evidenceID of [...evidenceIDs].slice(0, 20)) { const button = addText(list, "button", `Open evidence · ${evidenceID.slice(0, 13)}`, "evidence-button"); button.type = "button"; button.addEventListener("click", () => openEvidence(evidenceID, panel)); }
    panel.append(list);
  }
  const adjacentEdges = state.graph?.edges(id) || [];
  if (adjacentEdges.length) {
    addText(panel, "h3", "Relationships", "eyebrow");
    const list = document.createElement("div"); list.className = "neighbor-list";
    for (const edgeID of adjacentEdges.slice(0, 50)) {
      const edge = state.edgesByID.get(edgeID);
      if (!edge) continue;
      const source = state.nodes.find((item) => item.id === edge.source);
      const target = state.nodes.find((item) => item.id === edge.target);
      const from = source ? `${source.type}: ${source.label}` : edge.source;
      const to = target ? `${target.type}: ${target.label}` : edge.target;
      const button = addText(list, "button", `${edge.type}: ${from} → ${to}`, "neighbor-button");
      button.type = "button";
      button.addEventListener("click", () => showEdgeDetails(edgeID));
    }
    panel.append(list);
  }
}

function showEdgeDetails(id) {
  const edge = state.edgesByID.get(id) || state.edges.find((item) => item.id === id); if (!edge) return;
  const source = state.nodes.find((node) => node.id === edge.source); const target = state.nodes.find((node) => node.id === edge.target);
  const panel = $("#details"); state.panelRequests.invalidate(panel); panel.removeAttribute("aria-busy"); panel.replaceChildren(); addText(panel, "div", "RELATIONSHIP", "detail-type"); addText(panel, "div", edge.type, "detail-title");
  const details = [["From", source ? `${source.type}: ${source.label}` : edge.source], ["To", target ? `${target.type}: ${target.label}` : edge.target], ["Provenance", edge.metadata?.source || "Recorded graph relation"], ...confidenceDetails(edge)];
  for (const [label, value] of details) { const field = document.createElement("div"); field.className = "detail-field"; addText(field, "small", label); addText(field, "div", value); panel.append(field); }
  if (edge.evidence_id) { const button = addText(panel, "button", "Open linked evidence", "evidence-button"); button.type = "button"; button.addEventListener("click", () => openEvidence(edge.evidence_id, panel)); }
}

async function openEvidence(id, panel = $("#details")) {
  const request = state.panelRequests.begin(panel);
  const view = state.activeView;
  panel.setAttribute("aria-busy", "true");
  const original = [...panel.childNodes];
  function restore() {
    panel.replaceChildren(...original);
    panel.querySelector("button")?.focus();
  }
  panel.replaceChildren(); addText(panel, "p", "Loading evidence…", "muted");
  try {
    const evidence = await api(`/api/evidence/${encodeURIComponent(id)}`, { signal: request.signal });
    if (!request.isCurrent() || state.activeView !== view) return;
    panel.removeAttribute("aria-busy"); panel.replaceChildren();
    addText(panel, "div", "COLLECTED EVIDENCE", "detail-type"); addText(panel, "div", evidence.kind, "detail-title");
    const details = evidenceDetails({ ...evidence, created_at: evidence.created_at ? new Date(evidence.created_at).toLocaleString() : "" });
    for (const [label, value] of details) {
      if (!value) continue; const field = document.createElement("div"); field.className = "detail-field"; addText(field, "small", label); addText(field, "div", value); panel.append(field);
    }
    addText(panel, "pre", evidence.content || "No inline content was stored.", "evidence-content");
    addText(panel, "button", "Back", "button quiet").onclick = restore;
  } catch (error) {
    if (!request.isCurrent() || state.activeView !== view) return;
    panel.removeAttribute("aria-busy"); panel.replaceChildren();
    addText(panel, "p", `Evidence could not be loaded: ${error.message}`, "muted");
    addText(panel, "button", "Back", "button quiet").onclick = restore;
    toast(error.message, true);
  } finally {
    request.finish();
  }
}

function createGraph(nodes, edges) {
  const graph = new Graph({ type: "directed", multi: true, allowSelfLoops: false });
  const positions = graphLayout(nodes);
  for (const node of nodes) {
    const position = positions.get(node.id) || { x: 0, y: 0 };
    graph.addNode(node.id, { label: node.label, type: node.type, x: position.x, y: position.y, size: node.type === "finding" ? 6 : node.type === "evidence" ? 3.5 : 4.5, color: nodeColor(node.type), confidence: node.confidence, severity: node.severity, nodeId: node.id });
  }
  for (const edge of edges) {
    if (edge.source === edge.target || !graph.hasNode(edge.source) || !graph.hasNode(edge.target)) continue;
    graph.addEdgeWithKey(edge.id, edge.source, edge.target, { label: edge.type, size: 1, color: "#455565", edgeId: edge.id });
  }
  return { graph, positions };
}

async function loadGraph(view = state.activeView) {
  const request = state.viewRequests.begin(view);
  const status = $("#graph-status");
  if (graphPresentation(view) === "summary") {
    showInfrastructureStatus(graphStatusMessage(view, "loading"));
  } else {
    status.hidden = false;
    status.setAttribute("aria-busy", "true");
    status.textContent = graphStatusMessage(view, "loading");
  }
  try {
    const query = new URLSearchParams(); query.set("limit", "50000");
    const data = await api(`/api/graph?${query.toString()}`, { signal: request.signal });
    if (!request.isCurrent()) return;
    state.nodes = Array.isArray(data?.nodes) ? data.nodes : []; state.edges = Array.isArray(data?.edges) ? data.edges : [];
    state.graphTruncated = Boolean(data?.more);
    state.edgesByID = new Map(state.edges.map((edge) => [edge.id, edge]));
    if (state.graphTruncated) toast("Graph display is capped at 50,000 nodes. Use filters to focus the view.");
    const presentation = graphPresentation(state.activeView);
    if (presentation === "summary") {
      if (state.renderer) { state.renderer.kill(); state.renderer = null; }
      state.graph = null;
      renderInfrastructureSummary();
      status.hidden = true;
      status.removeAttribute("aria-busy");
      status.textContent = "";
      return;
    }
    if (presentation !== "interactive") return;
    $("#graph-empty").hidden = state.nodes.length !== 0;
    if (state.renderer) { state.renderer.kill(); state.renderer = null; }
    state.selected = "";
    state.moving = "";
    renderEmptyGraphDetails();
    const built = createGraph(state.nodes, state.edges);
    state.graph = built.graph;
    const positions = built.positions;
    renderLegend(state.nodes);
    state.graphNodePage = 0;
    renderAccessibleGraphNodes();
    $("#graph-container").querySelector("#sigma-container")?.remove();
    const container = document.createElement("div"); container.id = "sigma-container"; $("#graph-container").prepend(container);
    state.renderer = new Sigma(state.graph, container, { renderEdgeLabels: false, labelDensity: 0.08, labelGridCellSize: 90, labelRenderedSizeThreshold: 7, defaultNodeColor: palette.default, defaultEdgeColor: "#455565", nodeReducer: graphReducer, minCameraRatio: 0.08, maxCameraRatio: 8, stagePadding: 40 });
    state.renderer.on("clickNode", ({ node }) => showNodeDetails(node));
    state.renderer.on("clickEdge", ({ edge }) => showEdgeDetails(edge));
    state.renderer.on("downNode", ({ node, event }) => { state.moving = node; event.preventSigmaDefault(); });
    state.renderer.on("upNode", () => { state.moving = ""; });
    container.addEventListener("pointermove", (event) => {
      if (!state.moving || !state.renderer) return;
      const rect = container.getBoundingClientRect();
      const point = state.renderer.viewportToGraph({ x: event.clientX - rect.left, y: event.clientY - rect.top });
      state.graph.setNodeAttribute(state.moving, "x", point.x); state.graph.setNodeAttribute(state.moving, "y", point.y);
      state.renderer.scheduleRefresh({ partialGraph: { nodes: [state.moving] } });
    });
    container.addEventListener("pointerup", () => { state.moving = ""; });
    drawMinimap(positions);
    if (state.activeView === "infrastructure") renderInfrastructureSummary();
    status.hidden = true;
    status.removeAttribute("aria-busy");
    status.textContent = "";
  } catch (error) {
    if (!request.isCurrent()) return;
    if (graphPresentation(state.activeView) === "summary") {
      showInfrastructureStatus(graphStatusMessage(state.activeView, "failed", error.message));
    } else {
      status.hidden = false;
      status.removeAttribute("aria-busy");
      status.textContent = graphStatusMessage(state.activeView, "failed", error.message);
    }
    toast(error.message, true);
  }
}

function showInfrastructureStatus(message) {
  const target = $("#infrastructure-content");
  target.replaceChildren();
  const status = addText(target, "p", message, "muted");
  status.setAttribute("role", "status");
}

function drawMinimap(positions) {
  const host = $("#mini-map"); host.replaceChildren(); const canvas = document.createElement("canvas"); canvas.width = 240; canvas.height = 144; canvas.style.width = "100%"; canvas.style.height = "100%"; host.append(canvas);
  const context = canvas.getContext("2d"); if (!context) return;
  const points = minimapPoints(state.nodes, positions); if (!points.length) return;
  const xs = points.map(({ point }) => point.x), ys = points.map(({ point }) => point.y); const minX = Math.min(...xs), maxX = Math.max(...xs), minY = Math.min(...ys), maxY = Math.max(...ys);
  for (const { type, point } of points) { context.fillStyle = nodeColor(type); const x = 8 + (point.x - minX) / Math.max(.01, maxX - minX) * 224; const y = 8 + (point.y - minY) / Math.max(.01, maxY - minY) * 128; context.fillRect(x, y, 3, 3); }
}

function renderInfrastructureSummary() {
  disposeMap = mountMap($("#infrastructure-content"), state.nodes, state.edges, {
    truncated: state.graphTruncated,
    openGraph: sample ? null : () => setView("graph"),
    download: data => downloadBlob(new Blob([JSON.stringify(data,null,2)], {type:"application/json"}), "pentagra-map.json")
  });
}

function applyGraphFilters() {
  if (state.renderer) state.renderer.refresh();
  state.graphNodePage = 0;
  renderAccessibleGraphNodes();
}

async function loadScans() {
  const request = state.viewRequests.begin("scans");
  const target = $("#scans-list");
  target.setAttribute("aria-busy", "true");
  target.replaceChildren(); addText(target, "p", "Loading scan history…", "muted");
  try {
    const data = await api("/api/scans?limit=100", { signal: request.signal });
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); target.replaceChildren();
    const scans = Array.isArray(data) ? data : [];
    if (!scans.length) { addText(target, "p", "No saved audit sessions.", "muted"); return; }
    const table = document.createElement("table"); const head = document.createElement("thead"); const row = document.createElement("tr");
    for (const title of ["Engagement", "Profile", "Targets", "Preset", "Status", "Started", "Completed", "Execution"]) addText(row, "th", title);
    head.append(row); table.append(head); const body = document.createElement("tbody");
    for (const scan of scans) {
      const tr = document.createElement("tr");
      const targets = Array.isArray(scan.targets) ? scan.targets.join(", ") : "Targets unavailable";
      const started = scan.started_at ? new Date(scan.started_at).toLocaleString() : "Time unknown";
      const completed = scan.completed_at ? new Date(scan.completed_at).toLocaleString() : "—";
      for (const value of [scan.engagement || "Engagement unavailable", scan.profile || "Profile unavailable", targets, scan.preset || "—", scan.status || "unknown", started, completed]) addText(tr, "td", value);
      const action = document.createElement("td"); const button = addText(action, "button", "View execution", "button quiet"); button.type = "button"; button.setAttribute("aria-expanded", "false"); tr.append(action); body.append(tr);
      const detailRow = document.createElement("tr"); detailRow.hidden = true; const detailCell = document.createElement("td"); detailCell.colSpan = 8;
      const panel = document.createElement("div"); panel.className = "panel"; detailCell.append(panel); detailRow.append(detailCell); body.append(detailRow);
      button.addEventListener("click", async () => {
        if (state.activeView !== "scans") return;
        const expanded = button.getAttribute("aria-expanded") === "true";
        button.setAttribute("aria-expanded", String(!expanded)); detailRow.hidden = expanded;
        button.textContent = expanded ? "View execution" : "Hide execution";
        if (expanded) { state.panelRequests.invalidate(panel); panel.dataset.loaded = "false"; panel.removeAttribute("aria-busy"); return; }
        if (panel.dataset.loaded === "true") return;
        const detailRequest = state.panelRequests.begin(panel);
        panel.dataset.loaded = "loading"; panel.setAttribute("aria-busy", "true"); panel.replaceChildren(); addText(panel, "p", "Loading execution details…", "muted");
        try {
          const details = await api(`/api/scans/${encodeURIComponent(scan.id)}/execution`, { signal: detailRequest.signal });
          if (!detailRequest.isCurrent() || state.activeView !== "scans") return;
          panel.dataset.loaded = "true"; panel.removeAttribute("aria-busy");
          panel.replaceChildren();
          addText(panel, "p", `Execution outcome: ${details.execution_status || "unknown"}`, "muted");
          addText(panel, "p", formatReportSchemaVersion(details.schema_version), "muted");
          const toolVersions = formatToolVersions(details.tool_versions);
          if (toolVersions.length) {
            addText(panel, "h4", "Tool versions", "eyebrow");
            const versionList = document.createElement("ul");
            for (const version of toolVersions) addText(versionList, "li", version);
            panel.append(versionList);
          }
          addText(panel, "h4", "Authorized scope", "eyebrow");
          addText(panel, "p", formatScopeSummary(details.scope), "muted");
          addText(panel, "p", formatCoverageSummary(details.coverage), "muted");
          const limitations = formatLimitations(details.limitations);
          if (limitations.length) {
            addText(panel, "h4", "Limitations", "eyebrow");
            const limitationList = document.createElement("ul");
            for (const limitation of limitations) addText(limitationList, "li", limitation);
            panel.append(limitationList);
          }
          if (details.warnings?.length) {
            addText(panel, "h4", "Warnings", "eyebrow");
            const warnings = document.createElement("ul");
            for (const warning of details.warnings) addText(warnings, "li", warning);
            panel.append(warnings);
          }
          if (details.attempts?.length) {
            addText(panel, "h4", "Execution attempts", "eyebrow");
            const attempts = document.createElement("ul");
            for (const attempt of details.attempts) addText(attempts, "li", formatAttemptOutcome(attempt));
            panel.append(attempts);
          }
          if (!details.module_executions?.length) addText(panel, "p", "No module execution details were saved for this report.", "muted");
          for (const module of details.module_executions || []) {
            const section = document.createElement("details"); section.className = "execution-module";
            const summary = addText(section, "summary", `${module.module_id} · ${module.status}${module.reason ? ` · ${module.reason}` : ""}`);
            if (module.coverage) summary.textContent += ` · ${module.coverage.state} coverage`;
            if (module.failure) addText(section, "p", formatExecutionFailure(module.failure), "muted");
            const phases = formatModulePhaseOutcome(module);
            if (phases) addText(section, "p", phases, "muted");
            if (module.processes?.length) {
              addText(section, "h4", "Processes", "eyebrow");
              const processes = document.createElement("ul");
              for (const process of module.processes) addText(processes, "li", formatProcessOutcome(process));
              section.append(processes);
            }
            if (module.checks?.length) {
              addText(section, "h4", "Checks", "eyebrow");
              const checks = document.createElement("ul");
              for (const check of module.checks) {
                const item = document.createElement("li"); addText(item, "span", formatCheckOutcome(check));
                if (check.evidence_ids?.length) addText(item, "small", `${check.evidence_ids.length} linked evidence item${check.evidence_ids.length === 1 ? "" : "s"}`);
                if (check.finished_at) addText(item, "small", `Finished ${new Date(check.finished_at).toLocaleString()}`);
                if (check.configured_budget_ms) addText(item, "small", `Budget ${check.configured_budget_ms} ms`);
                checks.append(item);
              }
              section.append(checks);
            }
            panel.append(section);
          }
        } catch (error) {
          if (!detailRequest.isCurrent() || state.activeView !== "scans") return;
          panel.dataset.loaded = "false"; panel.replaceChildren(); addText(panel, "p", error.message, "muted");
          panel.removeAttribute("aria-busy");
        } finally {
          detailRequest.finish();
        }
      });
    }
    table.append(body); target.append(table);
  } catch (error) {
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); target.replaceChildren();
    addText(target, "p", `Scan history could not be loaded: ${error.message}`, "muted");
    toast(error.message, true);
  }
}

async function loadTimeline() {
  const request = state.viewRequests.begin("timeline");
  const target = $("#timeline-list");
  target.setAttribute("aria-busy", "true");
  target.replaceChildren(); addText(target, "p", "Loading audit timeline…", "muted");
  try {
    const data = await api("/api/timeline?limit=500", { signal: request.signal });
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); target.replaceChildren();
    const events = Array.isArray(data) ? data : [];
    if (!events.length) { addText(target, "p", "No scan events have been recorded yet.", "muted"); return; }
    for (const event of events) {
      const eventType = String(event.event_type || "unknown").replaceAll("_", " ");
      const row = document.createElement("article"); row.className = `timeline-event ${eventType.replaceAll(" ", "-")}`;
      addText(row, "strong", `${eventType} · ${event.label || "Unnamed event"}`);
      addText(row, "small", `${event.timestamp ? new Date(event.timestamp).toLocaleString() : "Time unknown"} · ${event.entity_type || "Entity type unknown"}${event.scan_id ? ` · ${event.scan_id}` : ""}`);
      if (event.details) addText(row, "p", event.details);
      target.append(row);
    }
  } catch (error) {
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); target.replaceChildren();
    addText(target, "p", `Audit timeline could not be loaded: ${error.message}`, "muted");
    toast(error.message, true);
  }
}

async function loadReports() {
  const request = ++state.reportListRequest;
  state.reportPreviewRequest += 1;
  state.compareRequest += 1;
  const list = $("#reports-list");
  const preview = $("#report-preview");
  const comparison = $("#report-compare-preview");
  state.reports = [];
  renderReportSelectors();
  list.replaceChildren();
  addText(list, "p", "Loading saved reports…", "muted");
  preview.hidden = true;
  preview.textContent = "";
  comparison.hidden = true;
  comparison.textContent = "";
  $("#report-preview-title").textContent = "Select a report to view its Markdown preview.";
  $("#report-compare-state").textContent = "Select two different saved reports to compare.";
  try {
    const reports = await api("/api/reports?limit=100");
    if (request !== state.reportListRequest || state.activeView !== "reports") return;
    state.reports = Array.isArray(reports) ? reports : [];
    list.replaceChildren();
    renderReportSelectors();
    if (!state.reports.length) {
      addText(list, "p", "No saved reports are available yet. Completed and partial scan reports appear here.", "muted");
      return;
    }
    for (const item of state.reports) {
      const card = document.createElement("article"); card.className = "report-card";
      const heading = document.createElement("div"); heading.className = "report-card-heading";
      addText(heading, "h3", item.title || `Report ${item.scan?.id || "unknown"}`);
      addText(heading, "span", item.execution_status || item.scan?.status || "unknown", `badge ${item.execution_status || item.scan?.status || ""}`);
      card.append(heading);
      addText(card, "p", `${item.scan?.engagement || "Engagement unavailable"} · ${item.scan?.profile || "Profile unavailable"} · ${item.scan?.targets?.join(", ") || "Targets unavailable"}`, "muted");
      if (item.summary) addText(card, "p", item.summary, "muted");
      addText(card, "p", formatCoverageSummary(item.coverage), "muted");
      addText(card, "small", `${number(item.asset_count)} assets · ${number(item.finding_count)} findings · ${number(item.evidence_count)} evidence${item.generated_at ? ` · generated ${new Date(item.generated_at).toLocaleString()}` : " · generation time unknown"}`, "muted");
      const versions = formatToolVersions(item.tool_versions);
      if (versions.length) addText(card, "small", `Tools: ${versions.join(" · ")}`, "muted");
      if (item.limitations?.length) {
        addText(card, "small", "Limitations", "eyebrow");
        const limitations = document.createElement("ul"); limitations.className = "report-limitations";
        for (const limitation of item.limitations) addText(limitations, "li", limitation);
        card.append(limitations);
      }
      const actions = document.createElement("div"); actions.className = "report-actions";
      const view = addText(actions, "button", "View report", "button primary"); view.type = "button"; view.addEventListener("click", () => viewReport(item));
      for (const format of ["json", "markdown"]) {
        const download = addText(actions, "button", `Download ${format === "json" ? "JSON" : "Markdown"}`, "button quiet");
        download.type = "button"; download.addEventListener("click", () => downloadReport(item.scan.id, format));
      }
      card.append(actions); list.append(card);
    }
  } catch (error) {
    if (request !== state.reportListRequest || state.activeView !== "reports") return;
    list.replaceChildren();
    addText(list, "p", `Saved reports could not be loaded: ${error.message}`, "muted");
    toast(error.message, true);
    renderReportSelectors();
  }
}

function renderReportSelectors() {
  const base = $("#report-compare-base");
  const current = $("#report-compare-current");
  for (const [select, placeholder] of [[base, "Choose baseline report"], [current, "Choose current report"]]) {
    select.replaceChildren();
    const empty = document.createElement("option"); empty.value = ""; empty.textContent = placeholder; select.append(empty);
    for (const item of state.reports) {
      const option = document.createElement("option"); option.value = item.scan.id;
      option.textContent = `${item.title || item.scan.id} · ${item.scan.engagement || "Engagement unavailable"} · ${item.scan.id}`;
      select.append(option);
    }
  }
  if (state.reports.length > 1) {
    base.value = state.reports[1].scan.id;
    current.value = state.reports[0].scan.id;
  }
  const update = () => {
    state.compareRequest += 1;
    $("#report-compare-preview").hidden = true;
    $("#compare-saved-reports").disabled = !base.value || !current.value || base.value === current.value;
    $("#report-compare-state").textContent = base.value && current.value && base.value !== current.value ? "Ready to compare the selected saved reports." : "Select two different saved reports to compare.";
  };
  base.onchange = update;
  current.onchange = update;
  update();
}

async function viewReport(item) {
  const request = ++state.reportPreviewRequest;
  const preview = $("#report-preview");
  preview.hidden = false;
  preview.textContent = "Loading report preview…";
  $("#report-preview-title").textContent = item.title || `Report ${item.scan.id}`;
  try {
    const options = reportMarkdownOptions();
    const query = new URLSearchParams({ format: "markdown", variant: options.variant, language: options.language });
    const response = await authenticatedFetch(`/api/reports/${encodeURIComponent(item.scan.id)}/export?${query}`, { credentials: "omit", cache: "no-store" });
    if (!response.ok) { const payload = await response.json().catch(() => ({})); throw new Error(payload.error || `Report request failed (${response.status})`); }
    const markdown = await response.text();
    if (request !== state.reportPreviewRequest || state.activeView !== "reports") return;
    preview.textContent = markdown;
  } catch (error) {
    if (request !== state.reportPreviewRequest || state.activeView !== "reports") return;
    preview.textContent = `Report preview is unavailable: ${error.message}`;
    toast(error.message, true);
  }
}

function reportMarkdownOptions() {
  return {
    variant: $("#report-variant")?.value || "both",
    language: $("#report-language")?.value || "en",
  };
}

async function downloadReport(id, format) {
  try {
    const query = new URLSearchParams({ format });
    let fileName = `pentagra-report.${format === "markdown" ? "md" : "json"}`;
    if (format === "markdown") {
      const options = reportMarkdownOptions();
      query.set("variant", options.variant);
      query.set("language", options.language);
      fileName = `pentagra-report-${options.variant}-${options.language}.md`;
    }
    const response = await authenticatedFetch(`/api/reports/${encodeURIComponent(id)}/export?${query}`, { credentials: "omit", cache: "no-store" });
    if (!response.ok) { const payload = await response.json().catch(() => ({})); throw new Error(payload.error || `Report export failed (${response.status})`); }
    downloadBlob(await response.blob(), fileName);
    toast(`${format === "markdown" ? "Markdown" : "JSON"} report downloaded.`);
  } catch (error) { toast(error.message, true); }
}

async function compareSavedReports() {
  const base = $("#report-compare-base").value;
  const current = $("#report-compare-current").value;
  const output = $("#report-compare-preview");
  const status = $("#report-compare-state");
  if (!base || !current || base === current) {
    status.textContent = "Choose two different saved reports.";
    output.hidden = true;
    return;
  }
  const request = ++state.compareRequest;
  output.hidden = false;
  output.textContent = "Comparing saved reports…";
  status.textContent = "The comparison preserves coverage and scope limitations.";
  const query = new URLSearchParams({ base, current, format: "markdown" });
  try {
    const response = await authenticatedFetch(`/api/reports/compare?${query}`, { credentials: "omit", cache: "no-store" });
    if (!response.ok) { const payload = await response.json().catch(() => ({})); throw new Error(payload.error || `Comparison failed (${response.status})`); }
    const markdown = await response.text();
    if (request !== state.compareRequest || state.activeView !== "reports") return;
    output.textContent = markdown;
    status.textContent = "Comparison ready. Review scope and coverage warnings before treating missing items as removed.";
  } catch (error) {
    if (request !== state.compareRequest || state.activeView !== "reports") return;
    output.textContent = `Report comparison is unavailable: ${error.message}`;
    status.textContent = "Comparison failed.";
    toast(error.message, true);
  }
}

async function loadFindings() {
  const request = state.viewRequests.begin("findings");
  const searchValue = $("#finding-search").value.trim().toLowerCase();
  const severityValue = $("#severity-filter").value;
  const target = $("#findings-list");
  target.setAttribute("aria-busy", "true");
  target.replaceChildren(); addText(target, "p", "Loading findings…", "muted");
  try {
    const data = await api("/api/graph?types=finding&limit=50000", { signal: request.signal });
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); target.replaceChildren();
    const nodes = Array.isArray(data?.nodes) ? data.nodes : [];
    const items = nodes.filter((node) => (!severityValue || node.severity === severityValue) && (!searchValue || `${node.label} ${node.metadata?.rationale || ""}`.toLowerCase().includes(searchValue)));
    if (!items.length) addText(target, "p", "No matching findings were recorded.", "muted");
    for (const finding of items) {
      const card = document.createElement("article"); card.className = `finding-card ${finding.severity}`;
      addText(card, "span", finding.severity || "unrated", "badge"); addText(card, "h3", finding.label);
      addText(card, "p", finding.metadata?.rationale || finding.metadata?.description || "The finding has no additional rationale stored.");
      if (finding.source_tool) addText(card, "small", `Source: ${finding.source_tool}`, "muted");
      const metadata = document.createElement("details");
      addText(metadata, "summary", "Assessment details");
      for (const [label, value] of findingDetails(finding)) addText(metadata, "small", `${label}: ${value}`, "muted");
      card.append(metadata);
      const ids = [...(finding.metadata?.evidence_ids || []), ...(finding.metadata?.lifecycle_evidence_ids || [])];
      for (const id of new Set(ids)) { const button = addText(card, "button", "Open evidence", "evidence-button"); button.type = "button"; button.addEventListener("click", () => openEvidence(id, card)); }
      const canonicalID = finding.metadata?.canonical_id;
      if (canonicalID) {
        const history = document.createElement("details"); history.className = "finding-history";
        addText(history, "summary", "Finding history");
        history.addEventListener("toggle", async () => {
          if (!history.open) { state.panelRequests.invalidate(history); history.dataset.loaded = "false"; history.removeAttribute("aria-busy"); return; }
          if (history.dataset.loaded === "true") return;
          const historyRequest = state.panelRequests.begin(history);
          history.dataset.loaded = "loading"; history.setAttribute("aria-busy", "true"); addText(history, "p", "Loading finding history…", "muted");
          try {
            const saved = await api(`/api/findings/${encodeURIComponent(canonicalID)}/history`, { signal: historyRequest.signal });
            if (!historyRequest.isCurrent() || state.activeView !== "findings") return;
            history.dataset.loaded = "true"; history.removeAttribute("aria-busy");
            renderFindingHistory(history, saved);
          } catch (error) {
            if (!historyRequest.isCurrent() || state.activeView !== "findings") return;
            history.dataset.loaded = "false"; history.replaceChildren(); addText(history, "summary", "Finding history"); addText(history, "p", error.message, "muted"); history.removeAttribute("aria-busy");
          } finally {
            historyRequest.finish();
          }
        });
        card.append(history);
      }
      target.append(card);
    }
  } catch (error) {
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); target.replaceChildren();
    addText(target, "p", `Findings could not be loaded: ${error.message}`, "muted");
    toast(error.message, true);
  }
}

function renderFindingHistory(target, history) {
  target.replaceChildren(); addText(target, "summary", "Finding history");
  addText(target, "p", `Lifecycle: ${history.status || "unknown"} · First seen: ${history.first_seen || "unknown"} · Last seen: ${history.last_seen || "unknown"}`, "muted");
  if (!history.events?.length) { addText(target, "p", "No saved observation history.", "muted"); return; }
  for (const event of history.events) {
    const article = document.createElement("article"); article.className = "history-event";
    addText(article, "h4", `${event.status || "unknown"} · ${event.observed_at || event.scan_id}`);
    if (event.scan_id) addText(article, "small", `Scan: ${event.scan_id}`, "muted");
    const snapshot = event.snapshot || {};
    if (snapshot.description || snapshot.rationale) addText(article, "p", snapshot.description || snapshot.rationale);
    if (snapshot.severity) addText(article, "small", `Severity: ${snapshot.severity}`, "muted");
    if (snapshot.remediation) addText(article, "p", `Remediation: ${snapshot.remediation}`);
    for (const id of event.evidence_ids || []) { const button = addText(article, "button", "Open evidence", "evidence-button"); button.type = "button"; button.addEventListener("click", () => openEvidence(id, article)); }
    target.append(article);
  }
}

async function loadEvidence() {
  const request = state.viewRequests.begin("evidence");
  const target = $("#evidence-list");
  target.setAttribute("aria-busy", "true");
  target.replaceChildren(); addText(target, "p", "Loading evidence…", "muted");
  try {
    const data = await api("/api/graph?types=evidence&limit=50000", { signal: request.signal });
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); target.replaceChildren();
    const nodes = Array.isArray(data?.nodes) ? data.nodes : [];
    if (!nodes.length) { addText(target, "p", "No evidence has been saved yet.", "muted"); return; }
    for (const item of nodes) { const row = document.createElement("div"); row.className = "evidence-row"; const detail = document.createElement("div"); addText(detail, "strong", item.label); addText(detail, "small", `${item.metadata?.source_tool || "unknown source"} · ${item.id}`); row.append(detail); const button = addText(row, "button", "View", "button quiet"); button.type = "button"; button.addEventListener("click", () => openEvidence(item.id, row)); target.append(row); }
  } catch (error) {
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); target.replaceChildren();
    addText(target, "p", `Evidence could not be loaded: ${error.message}`, "muted");
    toast(error.message, true);
  }
}

function markdownPreview(content) {
  const target = $("#note-preview"); target.replaceChildren();
  let inCode = false; let code = [];
  for (const line of content.split(/\r?\n/)) {
    if (line.startsWith("```")) { if (inCode) { addText(target, "pre", code.join("\n")); code = []; } inCode = !inCode; continue; }
    if (inCode) { code.push(line); continue; }
    if (!line.trim()) continue;
    const heading = /^(#{1,3})\s+(.+)$/.exec(line);
    if (heading) { addText(target, `h${heading[1].length}`, heading[2]); continue; }
    if (/^\s*[-*+]\s+/.test(line)) { addText(target, "p", `• ${line.replace(/^\s*[-*+]\s+/, "")}`); continue; }
    addText(target, "p", line);
  }
  if (inCode && code.length) addText(target, "pre", code.join("\n"));
}

function renderNoteLinks(note) {
  for (const [selector, values] of [["#note-links", note?.links || []], ["#note-backlinks", note?.backlinks || []]]) {
    const target = $(selector); target.replaceChildren();
    if (!values.length) addText(target, "span", "None", "muted");
    for (const value of values) {
      const button = addText(target, "button", value, "tag tag-link");
      button.type = "button";
      button.addEventListener("click", () => openNoteReference(value).catch((error) => toast(error.message, true)));
    }
  }
}

async function openNoteReference(label) {
  let note = state.notes.find((item) => item.title.toLowerCase() === label.toLowerCase());
  if (!note) {
    const candidates = await api(`/api/notes?limit=200&search=${encodeURIComponent(label)}`);
    note = candidates.find((item) => item.title.toLowerCase() === label.toLowerCase());
    if (note) state.notes = candidates;
  }
  if (note) {
    setView("notes", false);
    await selectNote(note);
    return;
  }
  let graphNode = state.nodes.find((item) => item.label.toLowerCase() === label.toLowerCase());
  if (!graphNode) {
    const data = await api(`/api/graph?search=${encodeURIComponent(label)}&limit=100`);
    graphNode = (data.nodes || []).find((item) => item.label.toLowerCase() === label.toLowerCase());
  }
  if (!graphNode) { toast(`No saved note or graph entity matches “${label}”.`, true); return; }
  setView("graph", false);
  if (!state.graph?.hasNode(graphNode.id)) await loadGraph();
  $("#graph-search").value = graphNode.label;
  $("#type-filter").value = graphNode.type;
  applyGraphFilters();
  showNodeDetails(graphNode.id);
}

function renderNoteHistory(items) {
  const target = $("#note-history"); target.replaceChildren();
  if (!items.length) { addText(target, "p", "No revisions yet.", "muted"); return; }
  for (const item of items) { const row = document.createElement("div"); row.className = "history-item"; addText(row, "div", `Revision ${item.revision} · ${new Date(item.updated_at).toLocaleString()}`); const restore = addText(row, "button", "Load revision into editor"); restore.type = "button"; restore.addEventListener("click", () => { $("#note-title").value = item.title; $("#note-content").value = item.content; $("#note-tags").value = item.tags.join(", "); markdownPreview(item.content); markUnsaved(); }); target.append(row); }
}

function renderAttachments(note) {
  const target = $("#note-attachments"); target.replaceChildren();
  const items = note?.attachments || [];
  if (!items.length) { addText(target, "p", "No attachments.", "muted"); return; }
  for (const attachment of items) {
    const row = document.createElement("div"); row.className = "attachment-row";
    const detail = document.createElement("div"); addText(detail, "strong", attachment.filename); addText(detail, "small", `${number(attachment.size)} bytes · ${attachmentDigestLabel(attachment.sha256)}`); row.append(detail);
    const actions = document.createElement("div"); actions.className = "attachment-actions";
    const download = addText(actions, "button", "Download", "button quiet"); download.type = "button"; download.addEventListener("click", async () => {
      try { const response = await authenticatedFetch(`/api/notes/${encodeURIComponent(note.id)}/attachments/${encodeURIComponent(attachment.id)}`, { credentials: "omit", cache: "no-store" }); if (!response.ok) throw new Error(`Download failed (${response.status})`); downloadBlob(await response.blob(), attachment.filename); } catch (error) { toast(error.message, true); }
    });
    const remove = addText(actions, "button", "Remove", "button quiet"); remove.type = "button"; remove.addEventListener("click", async () => {
      if (!window.confirm(`Delete attachment ${attachment.filename}?`)) return;
      const savedSelection = state.noteSelection; const savedNoteID = note.id;
      try {
        await api(`/api/notes/${encodeURIComponent(savedNoteID)}/attachments/${encodeURIComponent(attachment.id)}`, { method: "DELETE", body: JSON.stringify({ confirm: true }) });
        const updatedNote = await api(`/api/notes/${encodeURIComponent(savedNoteID)}`);
        applyForCurrentNoteSelection({ savedSelection, currentSelection: state.noteSelection, savedNoteID, currentNoteID: state.note?.id || "", apply: () => { state.note = updatedNote; renderAttachments(updatedNote); toast("Attachment deleted."); } });
      } catch (error) { toast(error.message, true); }
    });
    row.append(actions); target.append(row);
  }
}

async function uploadAttachment(file) {
  if (!file) return;
  if (!state.note?.id) { toast("Save the note before attaching a file.", true); return; }
  if (file.size < 1 || file.size > 5 * 1024 * 1024) { toast("Attachments must be between 1 byte and 5 MiB.", true); return; }
  const savedSelection = state.noteSelection; const savedNoteID = state.note.id;
  try {
    const response = await authenticatedFetch(`/api/notes/${encodeURIComponent(savedNoteID)}/attachments`, { method: "POST", credentials: "omit", cache: "no-store", headers: { "X-CSRF-Token": state.csrf, "X-File-Name": encodeURIComponent(file.name), "Content-Type": "application/octet-stream" }, body: file });
    if (!response.ok) { const payload = await response.json().catch(() => ({})); throw new Error(payload.error || `Upload failed (${response.status})`); }
    const updatedNote = await api(`/api/notes/${encodeURIComponent(savedNoteID)}`);
    applyForCurrentNoteSelection({ savedSelection, currentSelection: state.noteSelection, savedNoteID, currentNoteID: state.note?.id || "", apply: () => { state.note = updatedNote; renderAttachments(updatedNote); toast("Attachment stored in the local note database."); } });
  } catch (error) { toast(error.message, true); }
}

async function selectNote(note) {
	const pending = Boolean(state.saveTimer || state.noteDirty || state.noteSavePromise);
	const flushed = await flushNoteBeforeSwitch({
		pending,
		clearTimer: () => { clearTimeout(state.saveTimer); state.saveTimer = 0; },
		save: flushNoteDraft,
	});
	if (!flushed) return;
	const selection = ++state.noteSelection;
  state.note = note;
  $("#delete-note").disabled = false;
  $("#note-title").value = note.title; $("#note-content").value = note.content; $("#note-tags").value = note.tags.join(", "); $("#save-state").textContent = "Saved locally"; markdownPreview(note.content); renderNoteLinks(note);
  renderAttachments(note);
  await loadNoteHistory(note, selection);
	if (state.activeView !== "notes" || selection !== state.noteSelection || state.note?.id !== note.id) return;
  document.querySelectorAll(".note-row").forEach((row) => row.classList.toggle("selected", row.dataset.id === note.id));
}

async function loadNoteHistory(note, selection) {
  if (!note || selection !== state.noteSelection || state.note?.id !== note.id || state.activeView !== "notes") return;
  const historyTarget = $("#note-history");
  const historyRequest = state.panelRequests.begin(historyTarget);
  historyTarget.setAttribute("aria-busy", "true");
  historyTarget.replaceChildren(); addText(historyTarget, "p", "Loading note history…", "muted");
  try {
    const history = await api(`/api/notes/${encodeURIComponent(note.id)}/history`, { signal: historyRequest.signal });
    if (!historyRequest.isCurrent() || selection !== state.noteSelection || state.note?.id !== note.id || state.activeView !== "notes") return;
    historyTarget.removeAttribute("aria-busy");
    renderNoteHistory(history);
  } catch (error) {
    if (!historyRequest.isCurrent() || selection !== state.noteSelection || state.note?.id !== note.id || state.activeView !== "notes") return;
    historyTarget.removeAttribute("aria-busy");
    historyTarget.replaceChildren(); addText(historyTarget, "p", `Note history could not be loaded: ${error.message}`, "muted");
  } finally {
    historyRequest.finish();
  }
}

async function loadNotes(search = $("#note-search").value) {
  const request = state.viewRequests.begin("notes");
  const target = $("#notes-list");
  target.setAttribute("aria-busy", "true");
  target.replaceChildren(); addText(target, "p", "Loading notes…", "muted");
  try {
    const data = await api(`/api/notes?limit=200&search=${encodeURIComponent(search || "")}`, { signal: request.signal });
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); state.notes = Array.isArray(data) ? data : []; target.replaceChildren();
    if (!state.notes.length) addText(target, "p", "No notes match this search.", "muted");
    for (const note of state.notes) { const row = document.createElement("button"); row.className = `note-row ${state.note?.id === note.id ? "selected" : ""}`; row.dataset.id = note.id; addText(row, "strong", note.title); addText(row, "small", `${(Array.isArray(note.tags) ? note.tags : []).join(" · ") || "No tags"} · ${note.updated_at ? new Date(note.updated_at).toLocaleDateString() : "Date unknown"}`); row.addEventListener("click", () => selectNote(note).catch((error) => toast(error.message, true))); target.append(row); }
    if (!state.note && state.notes.length && request.isCurrent()) await selectNote(state.notes[0]);
  } catch (error) {
    if (!request.isCurrent()) return;
    target.removeAttribute("aria-busy"); target.replaceChildren(); addText(target, "p", `Notes could not be loaded: ${error.message}`, "muted"); toast(error.message, true);
  }
}

function markUnsaved() {
	state.noteRevision += 1;
	state.noteDirty = true;
  $("#save-state").textContent = "Unsaved changes"; markdownPreview($("#note-content").value);
  clearTimeout(state.saveTimer); state.saveTimer = setTimeout(() => { state.saveTimer = 0; void saveNote(); }, 650);
}

async function flushNoteDraft() {
	if (state.noteSavePromise) await state.noteSavePromise;
	if (state.noteDirty) return saveNote();
	return true;
}

async function saveNote() {
  clearTimeout(state.saveTimer); state.saveTimer = 0;
	const selection = state.noteSelection;
	const revision = state.noteRevision;
	const title = $("#note-title").value.trim();
	if (!title) {
		if (selection === state.noteSelection) $("#save-state").textContent = "Add a title to save";
		return false;
	}
	const payload = { id: "", title, content: $("#note-content").value, tags: $("#note-tags").value.split(",").map((tag) => tag.trim()).filter(Boolean) };
	const previousSave = state.noteSavePromise;
	const save = runSerializedNoteSave({
		previous: previousSave,
		isCurrent: () => selection === state.noteSelection,
		isAlreadySaved: () => !state.noteDirty && revision === state.noteRevision,
		save: async () => {
			const selectedNote = state.note;
			const savedNoteID = selectedNote?.id || "";
			const request = noteSaveRequest(selectedNote);
			payload.id = savedNoteID;
			if (selection === state.noteSelection) $("#save-state").textContent = "Saving…";
			try {
				const note = await api(request.path, { method: request.method, body: JSON.stringify(payload) });
				const current = isCurrentNoteSelection(selection, state.noteSelection, savedNoteID, state.note?.id || "");
				if (current) {
					state.note = note;
					if (revision === state.noteRevision) {
						state.noteDirty = false;
						$("#save-state").textContent = `Saved ${new Date(note.updated_at).toLocaleTimeString()}`;
					} else {
						$("#save-state").textContent = "Unsaved changes";
					}
					$("#delete-note").disabled = false;
					renderNoteLinks(note);
					await loadNotes();
				}
				return true;
			} catch (error) {
				if (selection === state.noteSelection) $("#save-state").textContent = "Save failed";
				toast(error.message, true);
				return false;
			}
		},
	});
	state.noteSavePromise = save;
	try {
		return await save;
	} finally {
		if (state.noteSavePromise === save) state.noteSavePromise = null;
	}
}

async function exportGraph(format) {
  if (format === "svg" || format === "png") return exportImage(format);
  if (format === "notes") return exportNotes();
  try {
    const response = await authenticatedFetch(`/api/export?format=${encodeURIComponent(format)}`, { credentials: "omit", cache: "no-store" });
    if (!response.ok) { const payload = await response.json().catch(() => ({})); throw new Error(payload.error || `Export failed (${response.status})`); }
    const blob = await response.blob(); const url = URL.createObjectURL(blob); const link = document.createElement("a"); link.href = url; link.download = `pentagra-graph.${format === "graphml" ? "graphml" : format}`; link.click(); URL.revokeObjectURL(url); toast(`${format.toUpperCase()} export downloaded.`);
  } catch (error) { toast(error.message, true); }
}

function downloadBlob(blob, filename) {
  const url = URL.createObjectURL(blob); const link = document.createElement("a"); link.href = url; link.download = filename; link.click(); setTimeout(() => URL.revokeObjectURL(url), 1000);
}

async function exportImage(format) {
  try {
  let graph = state.graph;
  if (!graph) {
    const data = await api("/api/graph?limit=50000");
    state.nodes = data.nodes || []; state.edges = data.edges || [];
    graph = createGraph(state.nodes, state.edges).graph;
    if (data.more) toast("Image export includes the first 50,000 graph nodes.");
  }
  if (!graph.order) { toast("There is no graph data to export.", true); return; }
  const width = 1600, height = 1000, padding = 90; const nodes = graph.nodes().map((id) => ({ id, ...graph.getNodeAttributes(id) })); const edges = graph.edges().map((id) => ({ id, source: graph.source(id), target: graph.target(id), ...graph.getEdgeAttributes(id) }));
  const xs = nodes.map((node) => node.x), ys = nodes.map((node) => node.y); const minX = Math.min(...xs), maxX = Math.max(...xs), minY = Math.min(...ys), maxY = Math.max(...ys);
  const point = (node) => ({ x: padding + (node.x - minX) / Math.max(.001, maxX - minX) * (width - padding * 2), y: padding + (node.y - minY) / Math.max(.001, maxY - minY) * (height - padding * 2) });
  const byID = new Map(nodes.map((node) => [node.id, node]));
  if (format === "svg") {
    const escape = (value) => String(value).replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;").replaceAll('"', "&quot;").replaceAll("'", "&apos;");
    const lines = edges.map((edge) => { const source = byID.get(edge.source), target = byID.get(edge.target); if (!source || !target) return ""; const a = point(source), b = point(target); return `<line x1="${a.x}" y1="${a.y}" x2="${b.x}" y2="${b.y}" stroke="#536574" stroke-opacity=".65" stroke-width="1.4"/>`; }).join("");
    const circles = nodes.map((node) => { const p = point(node); const label = nodes.length < 1200 ? `<text x="${p.x + 9}" y="${p.y + 4}" fill="#d6e0e9" font-size="11">${escape(String(node.label).slice(0, 72))}</text>` : ""; return `<circle cx="${p.x}" cy="${p.y}" r="${node.type === "finding" ? 6 : 4.5}" fill="${escape(node.color)}"/>${label}`; }).join("");
    const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="${width}" height="${height}" viewBox="0 0 ${width} ${height}"><rect width="100%" height="100%" fill="#0d1117"/><g>${lines}${circles}</g></svg>`;
    downloadBlob(new Blob([svg], { type: "image/svg+xml" }), "pentagra-graph.svg"); toast("SVG image downloaded."); return;
  }
  const canvas = document.createElement("canvas"); canvas.width = width; canvas.height = height; const context = canvas.getContext("2d"); if (!context) { toast("Canvas image export is unavailable in this browser.", true); return; }
  context.fillStyle = "#0d1117"; context.fillRect(0, 0, width, height); context.strokeStyle = "#536574"; context.lineWidth = 1.4;
  for (const edge of edges) { const source = byID.get(edge.source), target = byID.get(edge.target); if (!source || !target) continue; const a = point(source), b = point(target); context.beginPath(); context.moveTo(a.x, a.y); context.lineTo(b.x, b.y); context.stroke(); }
  for (const node of nodes) { const p = point(node); context.beginPath(); context.fillStyle = node.color || nodeColor(node.type); context.arc(p.x, p.y, node.type === "finding" ? 6 : 4.5, 0, Math.PI * 2); context.fill(); if (nodes.length < 1200) { context.fillStyle = "#d6e0e9"; context.font = "11px sans-serif"; context.fillText(String(node.label).slice(0, 72), p.x + 9, p.y + 4); } }
  canvas.toBlob((blob) => { if (blob) { downloadBlob(blob, "pentagra-graph.png"); toast("PNG image downloaded."); } else toast("PNG image could not be created.", true); }, "image/png");
  } catch (error) { toast(error.message, true); }
}

async function exportNotes() {
  try {
    const response = await authenticatedFetch("/api/notes/export?format=obsidian", { credentials: "omit", cache: "no-store" });
    if (!response.ok) { const payload = await response.json().catch(() => ({})); throw new Error(payload.error || `Export failed (${response.status})`); }
    downloadBlob(await response.blob(), "pentagra-notes.zip"); toast("Markdown notes archive downloaded.");
  } catch (error) { toast(error.message, true); }
}

async function initialize() {
  let session;
  const token = new URLSearchParams(location.hash.replace(/^#/, "")).get("token");
  try {
    if (sample) {
      session = {};
      $(".brand").href = "./index.html";
      $("#workspace-name").textContent = "Demo workspace";
      $("#refresh").hidden = true;
      for (const button of document.querySelectorAll("[data-view]")) button.hidden = !sampleViews.includes(button.dataset.view);
      $('[data-open-view="scans"]').hidden = true;
    } else if (token) {
      const response = await fetch("/api/session", { method: "POST", credentials: "omit", headers: { "Content-Type": "application/json", Accept: "application/json" }, body: JSON.stringify({ token }) });
      if (!response.ok) throw new Error("The one-time dashboard link is invalid or already used.");
      session = await response.json(); history.replaceState(null, "", `${location.pathname}${location.search}`);
    } else {
      try { state.session = sessionStorage.getItem("pentagra-session") || ""; } catch {}
      if (!state.session) throw new Error("Open the one-time dashboard link from the terminal.");
      session = await api("/api/session");
    }
    if (session.session) state.session = session.session;
    if (state.session) try { sessionStorage.setItem("pentagra-session", state.session); } catch {}
    state.csrf = session.csrf;
  } catch {
    $("#auth-state").hidden = false; document.querySelectorAll(".view").forEach((section) => { section.hidden = true; }); document.querySelector(".topbar").hidden = true; return;
  }
  $("#refresh").prepend(icon("refresh"));
  for (const button of document.querySelectorAll("[data-view]")) {
    button.prepend(icon(button.dataset.view));
    button.addEventListener("click", () => setView(button.dataset.view));
  }
  for (const button of document.querySelectorAll("[data-open-view]")) button.addEventListener("click", () => setView(button.dataset.openView));
  $("#refresh").addEventListener("click", () => setView(state.activeView));
  $("#compare-saved-reports").addEventListener("click", compareSavedReports);
  $("#graph-search").addEventListener("input", applyGraphFilters); $("#type-filter").addEventListener("change", applyGraphFilters);
  $("#graph-list-previous").addEventListener("click", () => { state.graphNodePage -= 1; renderAccessibleGraphNodes(); });
  $("#graph-list-next").addEventListener("click", () => { state.graphNodePage += 1; renderAccessibleGraphNodes(); });
  $("#fit-graph").addEventListener("click", () => resetGraphView(state.renderer));
  $("#show-all").addEventListener("click", () => {
    $("#graph-search").value = ""; $("#type-filter").value = "";
    state.selected = "";
    state.panelRequests.invalidate($("#details"));
    $("#details").removeAttribute("aria-busy");
    renderEmptyGraphDetails();
    applyGraphFilters();
  });
  $("#graph-export").addEventListener("change", (event) => { if (event.target.value) exportGraph(event.target.value); event.target.value = ""; });
  $("#finding-search").addEventListener("input", () => loadFindings()); $("#severity-filter").addEventListener("change", () => loadFindings());
  $("#note-search").addEventListener("input", () => loadNotes().catch((error) => toast(error.message, true)));
  $("#new-note").addEventListener("click", async () => {
		const pending = Boolean(state.saveTimer || state.noteDirty || state.noteSavePromise);
		const flushed = await flushNoteBeforeSwitch({ pending, clearTimer: () => { clearTimeout(state.saveTimer); state.saveTimer = 0; }, save: flushNoteDraft });
		if (!flushed) return;
		state.noteSelection += 1; state.noteRevision = 0; state.noteDirty = false; state.note = null;
		$("#delete-note").disabled = true; $("#note-title").value = "Untitled note"; $("#note-content").value = ""; $("#note-tags").value = ""; $("#note-history").replaceChildren(); markdownPreview(""); renderNoteLinks(null); renderAttachments(null);
		state.noteRevision = 1; state.noteDirty = true; await saveNote();
	});
  $("#delete-note").addEventListener("click", async () => {
    const note = state.note;
    if (!note) return;
    if (!window.confirm(`Delete note “${note.title}”? Incoming links will remain as unresolved references.`)) return;
    clearTimeout(state.saveTimer); state.saveTimer = 0; const deleteSelection = ++state.noteSelection; state.noteDirty = false;
    try {
      const request = noteDeleteRequest(note);
      await api(request.path, { method: request.method, body: request.body });
      if (deleteSelection !== state.noteSelection || state.note?.id !== note.id) { await loadNotes(); return; }
      state.note = null; $("#delete-note").disabled = true; $("#note-title").value = ""; $("#note-content").value = ""; $("#note-tags").value = ""; $("#note-history").replaceChildren(); $("#note-links").replaceChildren(); $("#note-backlinks").replaceChildren(); $("#note-attachments").replaceChildren(); $("#save-state").textContent = "Select or create a note"; markdownPreview("");
      await loadNotes();
      toast("Note deleted; incoming links remain available.");
    } catch (error) { toast(error.message, true); }
  });
  for (const input of ["#note-title", "#note-tags", "#note-content"]) $(input).addEventListener("input", markUnsaved);
  for (const button of document.querySelectorAll("[data-export]")) button.addEventListener("click", () => exportGraph(button.dataset.export));
  $("#export-notes")?.addEventListener("click", exportNotes);
  $("#note-attachment")?.addEventListener("change", async (event) => { await uploadAttachment(event.target.files?.[0]); event.target.value = ""; });
  const requestedView = new URLSearchParams(location.search).get("view") || (sample ? "infrastructure" : "overview");
  setView(requestedView);
}

initialize().catch((error) => toast(error.message, true));
