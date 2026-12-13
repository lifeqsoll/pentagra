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
