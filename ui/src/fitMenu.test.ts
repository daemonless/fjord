import { describe, it, expect } from 'vitest';
import { computeMenuPlacement } from './fitMenu';

describe('computeMenuPlacement', () => {
  it('keeps default left alignment when menu fits inside viewport', () => {
    expect(computeMenuPlacement({ left: 40, right: 360, width: 320 }, 1440)).toEqual({
      left: '',
      right: '',
    });
  });

  it('flips to right: 0 on desktop when right-aligning fits inside [8px, vw - 8px]', () => {
    expect(
      computeMenuPlacement({ left: 1400, right: 1720, width: 320 }, 1710, { left: 1108, right: 1428 }),
    ).toEqual({
      left: 'auto',
      right: '0',
    });
  });

  it('clamps menu inside [8px, vw - 8px] when right: 0 would overflow left on 390px phone', () => {
    const pos = computeMenuPlacement({ left: 94, right: 414, width: 320 }, 390, { left: -198, right: 122 });
    expect(pos).toEqual({ left: '-32px', right: 'auto' });
  });

  it('clamps leftward when parent right edge itself exceeds vw - 8px', () => {
    const pos = computeMenuPlacement({ left: 360, right: 560, width: 200 }, 390, { left: 188, right: 388 });
    expect(pos).toEqual({ left: '-178px', right: 'auto' });
  });

  it('pins to 8px left margin when menu takes full available width on narrow screen', () => {
    const pos = computeMenuPlacement({ left: 94, right: 468, width: 374 }, 390, { left: -252, right: 122 });
    expect(pos).toEqual({ left: '-86px', right: 'auto' });
  });

  it('shifts rightward when initial position is within 8px of left edge', () => {
    expect(computeMenuPlacement({ left: 2, right: 202, width: 200 }, 390)).toEqual({
      left: '6px',
      right: 'auto',
    });
  });
});
