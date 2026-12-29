import { useCallback, useLayoutEffect, useRef, useState } from "react";

type Layout = { view: HTMLElement; sheets: HTMLCollection };
type Anchor =
  | { index: number; align: "start" | "end" | "page" }
  | { index: number; fraction: number };

function bottom(sheets: HTMLCollection, index: number) {
  const sheet = sheets.item(index);
  return sheet instanceof HTMLElement
    ? sheet.offsetTop + sheet.offsetHeight
    : 0;
}

// Each visible stack has one box per physical page. The shared viewport
// starts at the same vertical origin as the stacks in all three layouts.
function pageAt(sheets: HTMLCollection, y: number) {
  let lo = 0;
  let hi = sheets.length - 1;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (bottom(sheets, mid) < y) lo = mid + 1;
    else hi = mid;
  }
  return lo;
}

// Preserve the reading position within a page as zoom, window width,
// loaded page dimensions or the narrow-screen view change.
function interval({ view, sheets }: Layout, index: number): [number, number] {
  const half = view.clientHeight / 2;
  const limit = view.scrollHeight - view.clientHeight;
  return [
    index === 0 ? 0 : Math.max(0, bottom(sheets, index - 1) - half),
    index === sheets.length - 1
      ? limit
      : Math.min(limit, bottom(sheets, index) - half),
  ];
}

function position(layout: Layout, anchor: Anchor) {
  const { index } = anchor;
  if ("fraction" in anchor) {
    const [from, to] = interval(layout, index);
    return from + anchor.fraction * (to - from);
  }
  const { view, sheets } = layout;
  if (anchor.align === "start") return 0;
  if (anchor.align === "end") return view.scrollHeight;
  const sheet = sheets.item(index);
  if (!(sheet instanceof HTMLElement)) return view.scrollTop;
  const gap = Math.max(16, (view.clientHeight - sheet.offsetHeight) / 2);
  return index === 0 ? 0 : sheet.offsetTop - gap;
}

export default function usePageWindow(
  count: number,
  textOnly: boolean,
  mapped: boolean
) {
  const pane = useRef<HTMLDivElement>(null);
  const stack = useRef<HTMLDivElement>(null);
  const jump = useRef<((page: number) => void) | null>(null);
  const anchor = useRef<Anchor>({ index: 0, align: "start" });
  const horizontal = useRef(0.5);
  const [range, setRange] = useState({ first: 0, last: 1, active: 1 });

  useLayoutEffect(() => {
    if (!pane.current || !stack.current) return;
    const view = pane.current;
    // A legacy transcript has no physical page positions. Keep the PDF
    // anchor intact when switching to the unpaginated text on small screens.
    if (textOnly && !mapped) {
      view.scrollTop = 0;
      return;
    }
    // A live collection follows page reordering even when the count is fixed.
    const sheets = stack.current.children;
    const layout = { view, sheets };
    if (anchor.current.index >= count)
      anchor.current = { index: 0, align: "start" };

    let lastTop: number;
    let panWidth: number;
    function update() {
      const height = view.clientHeight;
      const top = view.scrollTop;
      const active = anchor.current.index + 1;
      // Keep one viewport of pages ready beyond either edge.
      const first = height ? pageAt(sheets, top - height) : active - 1;
      const last = height ? pageAt(sheets, top + height * 2) : active - 1;
      lastTop = top;
      setRange((old) =>
        old.active === active && old.first === first && old.last === last
          ? old
          : { first, last, active }
      );
    }

    function restore() {
      panWidth = view.scrollWidth - view.clientWidth;
      view.scrollLeft = horizontal.current * panWidth;
      view.scrollTop = position(layout, anchor.current);
      update();
    }

    // Resizing can clamp the old position before the next scroll event.
    // Preserve intentional scrolling, even immediately after a zoom.
    function moved() {
      const clamped = Math.min(lastTop, view.scrollHeight - view.clientHeight);
      return Math.abs(view.scrollTop - clamped) > 0.5;
    }

    function scroll() {
      if (!view.clientHeight) return;
      if (panWidth > 0 && panWidth === view.scrollWidth - view.clientWidth)
        horizontal.current = view.scrollLeft / panWidth;
      if (!moved()) return;
      const top = view.scrollTop;
      if (top <= 1) anchor.current = { index: 0, align: "start" };
      else if (top + view.clientHeight >= view.scrollHeight - 1)
        anchor.current = { index: count - 1, align: "end" };
      else {
        const index = pageAt(sheets, top + view.clientHeight / 2);
        const [from, to] = interval(layout, index);
        anchor.current = {
          index,
          fraction: to > from ? (top - from) / (to - from) : 0.5,
        };
      }
      update();
    }

    jump.current = (number) => {
      anchor.current = { index: number - 1, align: "page" };
      restore();
    };

    const resize = new ResizeObserver(() => {
      if (moved()) scroll();
      else restore();
    });
    view.addEventListener("scroll", scroll, { passive: true });
    resize.observe(view);
    resize.observe(stack.current);
    restore();
    return () => {
      resize.disconnect();
      view.removeEventListener("scroll", scroll);
    };
  }, [count, textOnly, mapped]);

  const go = useCallback((page: number) => jump.current?.(page), []);
  return { pane, stack, range, jump: go };
}
