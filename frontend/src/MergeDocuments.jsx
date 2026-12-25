import React, { useEffect, useRef, useState } from "react";
import { useQueries, useQuery, useQueryClient } from "@tanstack/react-query";
import { useVirtualizer } from "@tanstack/react-virtual";
import {
  Check,
  ChevronDown,
  ChevronUp,
  FileText,
  Files,
  GripVertical,
  Image,
  LoaderCircle,
  Plus,
  Search,
  X,
} from "lucide-react";
import { mergeDocuments } from "../../api/generated/core.js";
import { fetchDocumentPage } from "./documentPage.js";
import useDragOrder from "./useDragOrder.js";
import "./MergeDocuments.css";

const limit = 100;
const batchSize = 50;
const dragType = "application/x-loom-merge-source";
const formats = {
  "application/pdf": "PDF",
  "image/jpeg": "JPEG",
  "image/png": "PNG",
};

function unavailable(doc) {
  if (!doc.original) return "Original unavailable";
  if (!Object.hasOwn(formats, doc.mime)) return "Unsupported format";
  if (doc.status === "processing") return "Processing";
  if (doc.status !== "ready" || !doc.revision) return "Unavailable";
  return "";
}

function details(doc) {
  const reason = unavailable(doc);
  if (reason) return reason;
  const pages =
    doc.pages && (doc.pages === 1 ? "1 page" : doc.pages + " pages");
  return [formats[doc.mime], pages, doc.date].filter(Boolean).join(" · ");
}

function SourceLabel({ doc }) {
  return (
    <span className="merge-label">
      <b title={doc.title}>{doc.title}</b>
      <span>{details(doc)}</span>
    </span>
  );
}

function batch(q, index) {
  const offset = index * batchSize;
  return {
    queryKey: ["documents", "merge", q, offset],
    queryFn: ({ signal }) =>
      fetchDocumentPage(
        { q, sort: "recent", limit: batchSize, offset },
        { signal }
      ),
    staleTime: 10_000,
    gcTime: 60_000,
    refetchInterval: ({ state }) =>
      state.data?.documents.some((doc) => doc.status === "processing")
        ? 3000
        : false,
  };
}

function Picker({ q, selected, toggle, busy }) {
  const scroll = useRef(null);
  const first = useQuery(batch(q, 0));
  const count = first.data?.total ?? 0;
  const rows = useVirtualizer({
    count,
    getScrollElement: () => scroll.current,
    estimateSize: () => 60,
    overscan: 5,
  });
  const visible = rows.getVirtualItems();
  const ranges = [
    ...new Set(visible.map(({ index }) => Math.floor(index / batchSize))),
  ].filter(Boolean);
  const extra = useQueries({ queries: ranges.map((i) => batch(q, i)) });
  const pages = new Map([[0, first]]);
  ranges.forEach((i, j) => pages.set(i, extra[j]));
  const failed = [first, ...extra].find(
    (result) => result.isError && !result.data
  );
  return (
    <div
      className="merge-picker"
      ref={scroll}
      role="list"
      aria-label="Available documents"
    >
      {failed ? (
        <button className="merge-retry" onClick={() => failed.refetch()}>
          Retry loading documents
        </button>
      ) : (
        !count && (
          <div className="merge-empty" role="status">
            {first.isPending ? "Loading…" : "No documents found."}
          </div>
        )
      )}
      <div style={{ height: rows.getTotalSize(), position: "relative" }}>
        {visible.map(({ index, start, size }) => {
          const doc = pages.get(Math.floor(index / batchSize)).data?.documents[
            index % batchSize
          ];
          const checked = doc && selected.some((item) => item.id === doc.id);
          return (
            <div
              key={index}
              className="merge-result"
              role="listitem"
              aria-posinset={index + 1}
              aria-setsize={count}
              style={{ height: size, transform: `translateY(${start}px)` }}
            >
              {doc && (
                <button
                  role="checkbox"
                  aria-checked={checked}
                  aria-label={doc.title}
                  aria-description={details(doc)}
                  data-id={doc.id}
                  disabled={
                    busy ||
                    (!checked &&
                      (!!unavailable(doc) || selected.length === limit))
                  }
                  onClick={() => toggle(doc)}
                >
                  {doc.mime.startsWith("image/") ? <Image /> : <FileText />}
                  <SourceLabel doc={doc} />
                  {checked ? <Check /> : <Plus />}
                </button>
              )}
            </div>
          );
        })}
      </div>
    </div>
  );
}

function MergeOrder({ selected, change, busy }) {
  const drag = useDragOrder(dragType, move);
  const list = useRef(null);
  const previousSize = useRef(selected.length);
  useEffect(() => {
    if (selected.length > previousSize.current)
      list.current?.lastElementChild?.scrollIntoView({ block: "nearest" });
    previousSize.current = selected.length;
  }, [selected.length]);

  function move(from, to) {
    if (from === to || busy) return;
    const next = [...selected];
    next.splice(to, 0, ...next.splice(from, 1));
    change(next);
    requestAnimationFrame(() =>
      list.current?.children[to]?.scrollIntoView({ block: "nearest" })
    );
  }

  const total = selected.reduce((sum, doc) => sum + (doc.pages || 0), 0);
  return (
    <div className="merge-order">
      <div className="merge-summary">
        <b>Merge order</b>
        <span role="status">
          {selected.length === limit
            ? "100 document limit"
            : selected.length > 0 &&
              selected.every((doc) => doc.pages) &&
              (total === 1 ? "1 page" : total + " pages")}
        </span>
      </div>
      {!selected.length ? (
        <div className="merge-empty">
          <Files />
          Select at least two documents.
        </div>
      ) : (
        <ol ref={list} aria-label="Merge order">
          {selected.map((doc, i) => (
            <li
              key={doc.id}
              data-id={doc.id}
              draggable={!busy}
              {...drag.row(i, doc.id)}
              onDragEnd={drag.end}
            >
              <GripVertical />
              <span className="merge-number">{i + 1}</span>
              <SourceLabel doc={doc} />
              <button
                aria-label={`Move ${doc.title} up`}
                title="Move up"
                disabled={busy || !i}
                onClick={() => move(i, i - 1)}
              >
                <ChevronUp />
              </button>
              <button
                aria-label={`Move ${doc.title} down`}
                title="Move down"
                disabled={busy || i === selected.length - 1}
                onClick={() => move(i, i + 1)}
              >
                <ChevronDown />
              </button>
              <button
                aria-label={`Remove ${doc.title}`}
                title="Remove"
                disabled={busy}
                onClick={() =>
                  change(selected.filter((item) => item.id !== doc.id))
                }
              >
                <X />
              </button>
            </li>
          ))}
        </ol>
      )}
    </div>
  );
}

export default function MergeDocuments({ initial, close, onMerged }) {
  const modal = useRef(null);
  const attempt = useRef(null);
  const client = useQueryClient();
  const [input, setInput] = useState("");
  const [query, setQuery] = useState("");
  const [selected, setSelected] = useState(() =>
    initial && !unavailable(initial) ? [initial] : []
  );
  const [deleteSources, setDeleteSources] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    const dialog = modal.current;
    const overflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    dialog.showModal();
    if (window.matchMedia("(pointer: fine)").matches)
      dialog.querySelector("input").focus();
    return () => {
      dialog.close();
      document.body.style.overflow = overflow;
    };
  }, []);

  useEffect(() => {
    const timer = setTimeout(() => setQuery(input.trim()), 180);
    return () => clearTimeout(timer);
  }, [input]);

  function change(next, remove = deleteSources) {
    attempt.current = null;
    setError("");
    setSelected(next);
    setDeleteSources(remove);
  }

  function toggle(doc) {
    const remaining = selected.filter((item) => item.id !== doc.id);
    change(remaining.length < selected.length ? remaining : [...selected, doc]);
  }

  async function submit() {
    if (busy || selected.length < 2) return;
    setBusy(true);
    setError("");
    try {
      attempt.current ??= crypto.randomUUID();
      const merged = await mergeDocuments({
        sources: selected.map(({ id, revision }) => ({ id, revision })),
        delete_sources: deleteSources,
        "Idempotency-Key": attempt.current,
      });
      onMerged(merged, deleteSources ? selected.map((doc) => doc.id) : []);
    } catch (err) {
      setError(err.message || "Couldn’t merge these documents.");
      setBusy(false);
      client.invalidateQueries({ queryKey: ["documents", "merge"] });
    }
  }

  return (
    <dialog
      ref={modal}
      className="merge-dialog"
      aria-labelledby="merge-title"
      onKeyDown={(e) => e.stopPropagation()}
      onCancel={(e) => {
        e.preventDefault();
        e.stopPropagation();
        if (!busy) close();
      }}
      onClick={(e) => {
        if (!busy && e.target === modal.current) close();
      }}
    >
      <div className="merge-layout">
        <header>
          <h2 id="merge-title">Merge documents</h2>
          <button aria-label="Close merge" disabled={busy} onClick={close}>
            <X />
          </button>
        </header>
        <div className="merge-columns">
          <div className="merge-sources">
            <div className="merge-search">
              <Search />
              <input
                type="search"
                aria-label="Search documents"
                placeholder="Search documents"
                maxLength={256}
                value={input}
                onChange={(e) => setInput(e.target.value)}
                disabled={busy}
              />
            </div>
            <Picker key={query} q={query} {...{ selected, toggle, busy }} />
          </div>
          <MergeOrder {...{ selected, change, busy }} />
        </div>
        <div className="merge-bottom">
          {error && <div role="alert">{error}</div>}
          <div className="merge-buttons">
            <label className="merge-delete-sources">
              <input
                type="checkbox"
                checked={deleteSources}
                disabled={busy}
                onChange={(event) => change(selected, event.target.checked)}
              />
              Delete source documents
            </label>
            <button onClick={close} disabled={busy}>
              Cancel
            </button>
            <button
              className="primary"
              disabled={busy || selected.length < 2}
              onClick={submit}
            >
              {busy ? (
                <>
                  <LoaderCircle className="spin" />
                  Merging…
                </>
              ) : (
                "Merge into PDF"
              )}
            </button>
          </div>
        </div>
      </div>
    </dialog>
  );
}
