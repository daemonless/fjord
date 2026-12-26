import { describe, expect, it } from 'vitest';
import { dockZoneLabel, isSplitDock, resolveDropDock } from './panelDock';

describe('panelDock helpers', () => {
  const rect = { left: 100, top: 50, width: 1000, height: 800 };

  it('maps bottom, left, right, and center/top regions to dock targets', () => {
    // Bottom third (ny >= 0.66 -> y >= 50 + 528 = 578)
    expect(resolveDropDock(rect, 600, 720)).toBe('bottom');
    expect(resolveDropDock(rect, 150, 780)).toBe('bottom');
    expect(resolveDropDock(rect, 1050, 780)).toBe('bottom');

    // Left zone (nx <= 0.32 -> x <= 420, ny < 0.66)
    expect(resolveDropDock(rect, 220, 300)).toBe('left');

    // Right zone (nx >= 0.68 -> x >= 780, ny < 0.66)
    expect(resolveDropDock(rect, 920, 300)).toBe('right');

    // Upper-center zone -> Full pane
    expect(resolveDropDock(rect, 600, 250)).toBe('full');
  });

  it('falls back to bottom for zero-size rectangles and validates split docks', () => {
    expect(resolveDropDock({ left: 0, top: 0, width: 0, height: 0 }, 50, 50)).toBe('bottom');
    expect(isSplitDock('bottom')).toBe(true);
    expect(isSplitDock('left')).toBe(true);
    expect(isSplitDock('right')).toBe(true);
    expect(isSplitDock('full')).toBe(false);
    expect(dockZoneLabel('right')).toBe('Dock Right');
    expect(dockZoneLabel('full')).toBe('Full Pane');
  });
});
