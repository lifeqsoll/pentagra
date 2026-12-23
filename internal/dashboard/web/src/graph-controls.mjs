export function resetGraphView(renderer) {
  if (!renderer) return false;
  renderer.getCamera().reset({ duration: 300 });
  return true;
}

export function graphPresentation(view) {
  if (view === "graph") return "interactive";
  if (view === "infrastructure") return "summary";
  return "none";
}

export function graphStatusMessage(view, phase, reason = "") {
  if (view === "infrastructure") {
    if (phase === "loading") return "Loading infrastructure map…";
    if (phase === "failed") return `Infrastructure data could not be loaded: ${reason}`;
  }
  if (view === "graph") {
    if (phase === "loading") return "Loading graph data…";
    if (phase === "failed") return `Graph data could not be loaded: ${reason}`;
  }
  return "";
}

export function summarizeInfrastructure(nodes, edges, truncated = false) {
  const groupCounts = new Map();
  const entities = Array.isArray(nodes) ? nodes : [];
  const relationships = Array.isArray(edges) ? edges : [];
  for (const node of entities) {
    const type = String(node?.type || "unknown");
    groupCounts.set(type, (groupCounts.get(type) || 0) + 1);
  }
  return {
    entityCount: entities.length,
    relationshipCount: relationships.length,
    truncated: Boolean(truncated),
    groups: [...groupCounts]
      .map(([type, count]) => ({ type, count }))
      .sort((left, right) => left.type.localeCompare(right.type)),
  };
}

export function minimapPoints(nodes, positions) {
  const typeByID = new Map(nodes.map((node) => [node.id, node.type]));
  const points = [];
  for (const [id, point] of positions) {
    points.push({ id, point, type: typeByID.get(id) });
  }
  return points;
}

export function filteredGraphNodePage(nodes, { query = "", type = "", page = 0, pageSize = 100 } = {}) {
  const search = String(query).trim().toLowerCase();
  const selectedType = String(type);
  const safePageSize = Number.isInteger(pageSize) && pageSize > 0 ? pageSize : 100;
  const matches = (Array.isArray(nodes) ? nodes : []).filter((node) => {
    if (selectedType && node.type !== selectedType) return false;
    return !search || String(node.label || "").toLowerCase().includes(search);
  });
  const pageCount = Math.max(1, Math.ceil(matches.length / safePageSize));
  const requestedPage = Number.isFinite(page) ? Math.trunc(page) : 0;
  const currentPage = Math.max(0, Math.min(requestedPage, pageCount - 1));
  const offset = currentPage * safePageSize;
  return {
    items: matches.slice(offset, offset + safePageSize),
    total: matches.length,
    page: currentPage,
    pageCount,
  };
}
