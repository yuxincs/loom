import {
  type KeyboardEvent,
  type RefObject,
  useEffectEvent,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  ArrowDown,
  ArrowUp,
  FileText,
  LoaderCircle,
  Pencil,
  Trash2,
  Undo2,
} from "lucide-react";
import type { GetThumbnailParams } from "../../api/generated/core.ts";
import ThumbnailImage from "./ThumbnailImage";
import { errorMessage } from "./errors";
import useDragOrder from "./useDragOrder";

type Edit = { order: number[]; from: number };
type Editor = ReturnType<typeof usePageEditor>;
type ToolbarProps = { editor: Editor; active: number; editHint: string };
type PageTarget = Pick<GetThumbnailParams, "id" | "revision" | "original"> & {
  go: (page: number) => void;
};

// Drafts only contain one-based page numbers from the stored revision.
// Both the scan and the OCR preview use the same permutation.
export function usePageEditor(
  count: number,
  editable: boolean,
  onSavePages: (pages: number[]) => Promise<void>,
  onEditingChange: (editing: boolean) => void
) {
  const original = useMemo(
    () => Array.from({ length: count }, (_, i) => i + 1),
    [count]
  );
  const [history, setHistory] = useState<Edit[] | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const focus = useRef<number | null>(null);
  const order = history?.at(-1)?.order ?? original;
  const dirty =
    order.length !== count || order.some((page, i) => page !== i + 1);
  const enabled = editable && !saving;

  const notify = useEffectEvent(onEditingChange);
  useLayoutEffect(() => {
    if (!dirty) return;
    notify(true);
    return () => notify(false);
  }, [dirty]);

  function change(from: number, to: number | null) {
    const page = order[from];
    if (
      !enabled ||
      from === to ||
      order.length < 2 ||
      !page ||
      (to != null && !order[to])
    )
      return;
    const next = order.slice();
    next.splice(from, 1);
    if (to != null) next.splice(to, 0, page);
    focus.current = Math.min(next.length, (to ?? from) + 1);
    setError("");
    setHistory([...(history ?? []), { order: next, from }]);
  }

  function undo() {
    const edit = history?.at(-1);
    if (!history || !edit || saving) return;
    focus.current = edit.from + 1;
    setError("");
    setHistory(history.slice(0, -1));
  }

  function cancel(active: number) {
    focus.current = order[active - 1] ?? 1;
    setError("");
    setHistory(null);
  }

  async function save() {
    if (!enabled || !dirty) return;
    setError("");
    setSaving(true);
    try {
      await onSavePages(order);
      setHistory(null);
    } catch (err) {
      setError(errorMessage(err, "Couldn’t save the page changes."));
    } finally {
      setSaving(false);
    }
  }

  return {
    order,
    dirty,
    enabled,
    saving,
    error,
    focus,
    editing: history !== null,
    canUndo: !!history?.length && !saving,
    start: () => setHistory([]),
    change,
    undo,
    cancel,
    save,
  };
}

export function EditToolbar({ editor, active, editHint }: ToolbarProps) {
  const { error, enabled, dirty, saving, canUndo, cancel, undo, save } = editor;
  const message = error || (!enabled && !saving && editHint);
  return (
    <div className="pdf-edit-bar">
      <span className="pdf-edit-label">Editing pages</span>
      <div className="pdf-edit-controls">
        <button
          aria-label="Undo"
          title="Undo"
          disabled={!canUndo}
          onClick={undo}
        >
          <Undo2 /> <span>Undo</span>
        </button>
        <button disabled={saving} onClick={() => cancel(active)}>
          Cancel
        </button>
        <button
          className="primary"
          onClick={save}
          disabled={!enabled || !dirty}
        >
          {saving ? (
            <>
              <LoaderCircle className="spin" /> Saving…
            </>
          ) : (
            "Save"
          )}
        </button>
      </div>
      {message && <div role="alert">{message}</div>}
    </div>
  );
}

const transferType = "application/x-loom-pdf-page";

function Thumbnail({
  id,
  revision,
  original,
  source,
  number,
  active,
  go,
  draggable,
}: PageTarget & {
  source: number;
  number: number;
  active: boolean;
  draggable: boolean;
}) {
  const [failed, fail] = useState(false);
  return (
    <button
      className="pdf-thumb"
      draggable={draggable}
      aria-label={`Go to page ${number}`}
      aria-current={active ? "page" : undefined}
      tabIndex={active ? 0 : -1}
      onClick={() => go(number)}
    >
      <span className="pdf-miniature">
        {failed ? (
          <FileText />
        ) : (
          <ThumbnailImage
            {...{ id, revision, original }}
            page={source}
            width={212}
            onError={() => fail(true)}
          />
        )}
      </span>
      <span>{number}</span>
    </button>
  );
}

function PageActions({
  editor,
  index,
  active,
}: {
  editor: Editor;
  index: number;
  active: boolean;
}) {
  const { enabled, order, change } = editor;
  const number = index + 1;
  const tabIndex = active ? 0 : -1;
  return (
    <div className="pdf-page-actions">
      <button
        aria-label={`Move page ${number} up`}
        title="Move up"
        tabIndex={tabIndex}
        disabled={!enabled || !index}
        onClick={() => change(index, index - 1)}
      >
        <ArrowUp />
      </button>
      <button
        aria-label={`Move page ${number} down`}
        title="Move down"
        tabIndex={tabIndex}
        disabled={!enabled || number === order.length}
        onClick={() => change(index, index + 1)}
      >
        <ArrowDown />
      </button>
      <button
        aria-label={`Remove page ${number}`}
        title={order.length === 1 ? "Keep at least one page" : "Remove page"}
        tabIndex={tabIndex}
        disabled={!enabled || order.length === 1}
        onClick={() => change(index, null)}
      >
        <Trash2 />
      </button>
    </div>
  );
}

export function focusThumbnail(rail: HTMLDivElement | null, page: number) {
  rail?.children[page - 1]
    ?.querySelector<HTMLButtonElement>(".pdf-thumb")
    ?.focus({ preventScroll: true });
}

export function PageRail({
  id,
  revision,
  original,
  rail,
  railId,
  open,
  editor,
  editHint,
  active,
  go,
  jump,
}: PageTarget &
  ToolbarProps & {
    rail: RefObject<HTMLDivElement | null>;
    railId: string;
    open: boolean;
    jump: (page: number) => void;
  }) {
  const { order, editing, enabled, change, start } = editor;
  const drag = useDragOrder(transferType, change);
  const draggable = !!enabled && order.length > 1;

  useLayoutEffect(() => {
    if (!open || !rail.current) return;
    const list = rail.current;
    const item = list.children[active - 1];
    if (!(item instanceof HTMLElement)) return;
    const end = item.offsetTop + item.offsetHeight;
    if (item.offsetTop < list.scrollTop) list.scrollTop = item.offsetTop;
    else if (end > list.scrollTop + list.clientHeight)
      list.scrollTop = end - list.clientHeight;
  }, [active, open, order, editing, rail]);

  function navigate(event: KeyboardEvent<HTMLDivElement>) {
    if (
      (event.metaKey || event.ctrlKey) &&
      event.key.toLowerCase() === "z" &&
      editing
    ) {
      event.preventDefault();
      editor.undo();
      return;
    }
    // The reader can scroll while keyboard focus stays on a thumbnail.
    // Never act on another sheet just because it scrolled into view.
    if (!(event.target instanceof Element)) return;
    const current = Number(
      event.target.closest<HTMLElement>(".pdf-thumb-row")?.dataset.page
    );
    if (!current) return;
    if (
      editing &&
      event.key === "Delete" &&
      event.target.matches(".pdf-thumb")
    ) {
      event.preventDefault();
      change(current - 1, null);
      return;
    }
    const destination = {
      ArrowUp: current - 1,
      ArrowDown: current + 1,
      Home: 1,
      End: order.length,
    }[event.key];
    if (destination == null) return;
    event.preventDefault();
    const number = Math.min(order.length, Math.max(1, destination));
    if (event.altKey && enabled) return change(current - 1, number - 1);
    focusThumbnail(rail.current, number);
    jump(number);
  }

  return (
    <div id={railId} className="pdf-sidebar" hidden={!open}>
      {!editing && (enabled || editHint) && (
        <div className="pdf-edit-start">
          <button
            onClick={() => {
              focusThumbnail(rail.current, active);
              start();
            }}
            disabled={!enabled}
            title={editHint || "Edit pages"}
          >
            <Pencil /> Edit pages
          </button>
          {!enabled && editHint && <span>{editHint}</span>}
        </div>
      )}
      <div
        ref={rail}
        role="navigation"
        aria-label="Page thumbnails"
        className="pdf-thumbnails"
        onKeyDown={navigate}
        onDragEnd={drag.end}
      >
        {order.map((source, index) => (
          <div
            key={source}
            className="pdf-thumb-row"
            data-page={index + 1}
            data-source-page={source}
            data-dragging={drag.from === index || undefined}
            {...drag.row(index, draggable ? index : null)}
          >
            <Thumbnail
              key={original ? "original" : "corrected"}
              {...{ id, revision, original, source, go, draggable }}
              number={index + 1}
              active={active === index + 1}
            />
            {editing && (
              <PageActions
                {...{ editor, index }}
                active={active === index + 1}
              />
            )}
          </div>
        ))}
      </div>
    </div>
  );
}
