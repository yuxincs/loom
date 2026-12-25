import React, {
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { FileText, PanelLeft, ScanText } from "lucide-react";
import PdfPage, { usePdf } from "./PdfPage.jsx";
import usePageWindow from "./usePageWindow.js";
import "./PdfReader.css";
import { EditToolbar, PageRail, usePageEditor } from "./PageEditor.jsx";

const compact = window.matchMedia("(max-width: 680px)");

export default function PdfReader({
  id,
  count: originalCount,
  revision,
  original,
  corrections,
  editable,
  editHint,
  onSavePages,
  onStale,
  onEditingChange,
  renderPages,
  zoom,
  hidden,
  split,
  transcript,
  mapped,
  children,
}) {
  const editor = usePageEditor(
    originalCount,
    editable,
    onSavePages,
    onEditingChange
  );
  const { order, dirty, editing } = editor;
  const session = usePdf(id, revision, onStale);
  const byPage = useMemo(
    () => new Map(corrections?.map((item) => [item.page, item])),
    [corrections]
  );
  const count = order.length;
  const text = useMemo(
    () => (dirty && transcript ? renderPages(order) : transcript),
    [dirty, transcript, renderPages, order]
  );
  const { pane, stack, range, jump } = usePageWindow(count, hidden, mapped);
  const [narrow, setNarrow] = useState(compact.matches);
  const [collapsed, setCollapsed] = useState(false);
  const [drawer, setDrawer] = useState(false);
  const rail = useRef(null);
  const railId = useId();
  const hasRail = originalCount > 1;
  const open = !hidden && hasRail && (narrow ? drawer : !collapsed);
  const label = open ? "Hide thumbnails" : "Show thumbnails";

  useEffect(() => {
    function resize() {
      setNarrow(compact.matches);
      setDrawer(false);
    }
    compact.addEventListener("change", resize);
    return () => compact.removeEventListener("change", resize);
  }, []);

  // Only jump after both stacks have the new order. Jumping before React
  // commits would read the height and position of the old sheet instead.
  useLayoutEffect(() => {
    const number = editor.focus.current;
    if (number == null) return;
    editor.focus.current = null;
    jump(number);
    const target = open
      ? rail.current.children[number - 1]?.querySelector(".pdf-thumb")
      : pane.current;
    target?.focus({ preventScroll: true });
  });

  useEffect(() => {
    if (hidden) setDrawer(false);
    if (!drawer || !open) return;
    const dialog = pane.current.closest("dialog");
    // Dismiss the drawer before the parent reader handles Escape.
    function dismiss(event) {
      if (event.target !== dialog) return;
      event.preventDefault();
      event.stopPropagation();
      setDrawer(false);
    }
    dialog.addEventListener("cancel", dismiss, true);
    return () => dialog.removeEventListener("cancel", dismiss, true);
  }, [drawer, open, pane, hidden]);

  function go(number) {
    jump(number);
    setDrawer(false);
  }

  return (
    <div className={open ? "pdf-view has-rail" : "pdf-view"}>
      <div className="tools">
        <div className="original-tools">
          {!hidden && hasRail && (
            <div className="pdf-location">
              <button
                title={label}
                aria-label={label}
                aria-expanded={open}
                aria-controls={railId}
                onClick={() => {
                  if (narrow) setDrawer(!drawer);
                  else setCollapsed(!collapsed);
                }}
              >
                <PanelLeft />
              </button>
              <span>
                {range.active} of {count}
              </span>
            </div>
          )}
          {split && (
            <span className="pane-title">
              <FileText />
              Original
            </span>
          )}
          {children}
        </div>
        {split && (
          <span className="pane-title ocr-tools">
            <ScanText />
            OCR text
          </span>
        )}
      </div>
      {editing && (
        <EditToolbar
          editor={editor}
          active={range.active}
          editHint={editHint}
        />
      )}
      <div className="pdf-layout">
        {open && narrow && (
          <button
            className="pdf-scrim"
            aria-label="Dismiss thumbnails"
            onClick={() => setDrawer(false)}
          />
        )}
        {hasRail && (
          <PageRail
            {...{
              id,
              revision,
              original,
              rail,
              railId,
              open,
              editor,
              editHint,
              go,
              jump,
            }}
            active={range.active}
          />
        )}
        <div
          ref={pane}
          className="canvas reader-pages"
          tabIndex={0}
          inert={narrow && open}
        >
          <div
            className={split && mapped ? "page-stack paired" : "page-stack"}
            style={{ "--pages": count, "--scale": hidden ? 1 : zoom / 100 }}
          >
            <div
              className="pdf-pages"
              role="region"
              aria-label="PDF pages"
              hidden={hidden}
              ref={hidden ? null : stack}
            >
              {order.map((source, i) => (
                <PdfPage
                  key={source}
                  session={session}
                  number={i + 1}
                  source={source}
                  order={order}
                  jump={jump}
                  correction={original ? undefined : byPage.get(source)}
                  render={!hidden && i >= range.first && i <= range.last}
                />
              ))}
            </div>
            <div
              className="ocr-pages"
              role="region"
              aria-label="OCR text"
              hidden={!transcript}
              ref={hidden ? stack : null}
            >
              {text}
            </div>
          </div>
        </div>
      </div>
    </div>
  );
}
