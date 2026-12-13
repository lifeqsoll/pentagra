export function resetGraphView(renderer) {
  if (!renderer) return false;
  renderer.getCamera().reset({ duration: 300 });
  return true;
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
