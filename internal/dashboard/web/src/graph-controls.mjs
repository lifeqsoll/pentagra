export function resetGraphView(renderer) {
  if (!renderer) return false;
  renderer.getCamera().reset({ duration: 300 });
  return true;
}
