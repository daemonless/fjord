export type SplitDock = 'bottom' | 'left' | 'right';
export type PanelDock = SplitDock | 'full';

export interface DockRect {
  left: number;
  top: number;
  width: number;
  height: number;
}

const DOCK_KEY = 'fjord.drawerDock';

export function isSplitDock(v: unknown): v is SplitDock {
  return v === 'bottom' || v === 'left' || v === 'right';
}

export function loadSplitDock(): SplitDock {
  try {
    const v = localStorage.getItem(DOCK_KEY);
    if (isSplitDock(v)) return v;
  } catch {}
  return 'bottom';
}

export function saveSplitDock(dock: SplitDock): void {
  try {
    localStorage.setItem(DOCK_KEY, dock);
  } catch {}
}

/**
 * Maps a pointer position inside the StackDetail workspace rectangle to one of
 * the four code-server-style dock targets:
 *  - bottom third (y >= 66%): 'bottom'
 *  - left third of upper two-thirds (x <= 32%): 'left'
 *  - right third of upper two-thirds (x >= 68%): 'right'
 *  - center/top region: 'full' (maximized panel)
 */
export function resolveDropDock(rect: DockRect, clientX: number, clientY: number): PanelDock {
  if (rect.width <= 0 || rect.height <= 0) return 'bottom';
  const nx = Math.min(1, Math.max(0, (clientX - rect.left) / rect.width));
  const ny = Math.min(1, Math.max(0, (clientY - rect.top) / rect.height));
  if (ny >= 0.66) return 'bottom';
  if (nx <= 0.32) return 'left';
  if (nx >= 0.68) return 'right';
  return 'full';
}

export function dockZoneLabel(dock: PanelDock): string {
  switch (dock) {
    case 'left':
      return 'Dock Left';
    case 'right':
      return 'Dock Right';
    case 'full':
      return 'Full Pane';
    default:
      return 'Dock Bottom';
  }
}
