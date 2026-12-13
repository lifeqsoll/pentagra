export function createViewRequests() {
  let activeView = "";
  let sequence = 0;
  const pending = new Map();

  return {
    activate(view) {
      activeView = view;
      for (const [pendingView, request] of pending) {
        if (pendingView !== view) {
          request.controller.abort();
          pending.delete(pendingView);
        }
      }
    },

    begin(view) {
      pending.get(view)?.controller.abort();
      const request = { id: ++sequence, controller: new AbortController() };
      pending.set(view, request);
      return {
        id: request.id,
        signal: request.controller.signal,
        isCurrent: () => activeView === view && pending.get(view) === request && !request.controller.signal.aborted,
      };
    },
  };
}

export function createPanelRequests() {
  let pending = new WeakMap();
  const active = new Set();
  return {
    begin(panel) {
      const previous = pending.get(panel);
      previous?.abort();
      if (previous) active.delete(previous);
      const controller = new AbortController();
      pending.set(panel, controller);
      active.add(controller);
      let finished = false;
      const finish = () => {
        if (finished) return;
        finished = true;
        active.delete(controller);
        if (pending.get(panel) === controller) pending.delete(panel);
      };
      return {
        signal: controller.signal,
        isCurrent: () => pending.get(panel) === controller && !controller.signal.aborted && panel.isConnected !== false,
        finish,
      };
    },
    invalidate(panel) {
      const controller = pending.get(panel);
      controller?.abort();
      if (controller) active.delete(controller);
      pending.delete(panel);
    },
    invalidateAll() {
      for (const controller of active) controller.abort();
      active.clear();
      pending = new WeakMap();
    },
  };
}
