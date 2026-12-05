// A dropdown that hangs from its button's left edge. Buttons near the right
// of a header (Open ▾, the restart policy, Sign in) grew menus off the
// window: the rename box lost its ending and its Save. This opens it
// leftwards when rightwards would not fit, clamps within [8px, 100vw - 8px] on
// narrow screens so right-aligning never pushes the menu off the left edge,
// and keeps it no wider than the window. Measured again whenever its size
// changes, which covers a <details> menu (zero-sized while closed) and content
// that swaps.
export type MenuPlacement = { left: string; right: string };

export function computeMenuPlacement(
  rect: { left: number; right: number; width: number },
  viewportWidth: number,
  rightAlignedRect?: { left: number; right: number },
): MenuPlacement {
  if (rect.width <= 0 || viewportWidth <= 0) {
    return { left: '', right: '' };
  }
  const margin = 8;
  if (rect.right > viewportWidth - margin) {
    if (
      rightAlignedRect !== undefined &&
      rightAlignedRect.left >= margin &&
      rightAlignedRect.right <= viewportWidth - margin
    ) {
      return { left: 'auto', right: '0' };
    }
    const targetLeft = Math.max(margin, viewportWidth - rect.width - margin);
    return { left: `${targetLeft - rect.left}px`, right: 'auto' };
  }
  if (rect.left < margin) {
    return { left: `${margin - rect.left}px`, right: 'auto' };
  }
  return { left: '', right: '' };
}

export function fitMenu(node: HTMLElement) {
  node.style.maxWidth = 'calc(100vw - 16px)';
  const place = () => {
    const vw = document.documentElement?.clientWidth || window.innerWidth;
    node.style.left = '';
    node.style.right = '';
    const r = node.getBoundingClientRect();
    if (r.width <= 0) return;
    let rightAlignedRect: { left: number; right: number } | undefined;
    if (r.right > vw - 8) {
      node.style.left = 'auto';
      node.style.right = '0';
      const rr = node.getBoundingClientRect();
      rightAlignedRect = { left: rr.left, right: rr.right };
    }
    const pos = computeMenuPlacement(r, vw, rightAlignedRect);
    node.style.left = pos.left;
    node.style.right = pos.right;
  };
  place();
  const ro = new ResizeObserver(place);
  ro.observe(node);
  window.addEventListener('resize', place);
  return {
    destroy() {
      ro.disconnect();
      window.removeEventListener('resize', place);
    },
  };
}
