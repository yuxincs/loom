import { useCallback, useLayoutEffect, useRef, useState } from "react";

// Each visible stack has one box per physical page. The shared viewport
// starts at the same vertical origin as the stacks in all three layouts.
function pageAt(sheets, y) {
  let lo = 0;
  let hi = sheets.length - 1;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    const sheet = sheets[mid];
    if (sheet.offsetTop + sheet.offsetHeight < y) lo = mid + 1;
    else hi = mid;
  }
  return lo;
}

// Preserve the reading position within a page as zoom, window width,
// loaded page dimensions or the narrow-screen view change.
function interval({ view, sheets }, index) {
  const half = view.clientHeight / 2;
  const limit = view.scrollHeight - view.clientHeight;
  const bottom = (i) => sheets[i].offsetTop + sheets[i].offsetHeight;
  return [
    index === 0 ? 0 : Math.max(0, bottom(index - 1) - half),
    index === sheets.length - 1 ? limit : Math.min(limit, bottom(index) - half),
  ];
}

function position({ view, sheets }, { index, fraction, align }) {
  const sheet = sheets[index];
  if (align === "start") return 0;
  if (align === "end") return view.scrollHeight;
  if (align === "page") {
    const gap = Math.max(16, (view.clientHeight - sheet.offsetHeight) / 2);
    return index === 0 ? 0 : sheet.offsetTop - gap;
  }
  const [from, to] = interval({ view, sheets }, index);
  return from + fraction * (to - from);
}

export default function usePageWindow(count, textOnly, mapped) {
  const pane = useRef(null);
  const stack = useRef(null);
  const jump = useRef(null);
  const anchor = useRef({ index: 0, align: "start" });
  const horizontal = useRef(0.5);
  const [range, setRange] = useState({ first: 0, last: 1, active: 1 });

  useLayoutEffect(() => {
    const view = pane.current;
    // A legacy transcript has no physical page positions. Keep the PDF
    // anchor intact when switching to the unpaginated text on small screens.
    if (textOnly && !mapped) {
      view.scrollTop = 0;
      return;
    }
    const sheets = stack.current.children;
    const layout = { view, sheets };
    if (anchor.current.index >= count)
      anchor.current = { index: 0, align: "start" };

    let lastTop;
    let panWidth;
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

  const go = useCallback((number) => jump.current(number), []);
  return { pane, stack, range, jump: go };
}
