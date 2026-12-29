import { createRoot } from "react-dom/client";
import { useState, useEffect, useRef, useLayoutEffect } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import DocumentWindow, {
  showUpload,
  useDocuments,
  useUploadStatus,
  type PendingUpload,
  type ViewMode,
} from "./DocumentWindow";
import { pagesContaining } from "./documentPage";
import Reader, { type DocumentChange } from "./Reader";
import { Btn, Sheet, Status, date, format } from "./DocumentDisplay";
import MergeDocuments from "./MergeDocuments";
import { DuplicateCount } from "./Duplicates";
import { previewText, queryPattern } from "./searchPassage";
import {
  Combine,
  Copy,
  Files,
  Star,
  Search,
  X,
  ArrowDownUp,
  LayoutGrid,
  List,
  FileText,
  Menu,
  Pencil,
  ChevronDown,
  Inbox,
  RefreshCw,
  Upload,
  LoaderCircle,
  Activity,
  Workflow,
} from "lucide-react";
import "@fontsource-variable/inter/index.css";
import "./style.css";

import Metrics, { useSearchLatency } from "./Metrics";
import Workflows from "./Workflows";
import Uploads from "./Upload";
import { activity } from "./processing";
import { forgetReaders, rememberDetail } from "./readerCache";
import { CollectionEditor, CollectionNav, useCollections } from "./Collections";
import {
  editDocumentPages,
  reprocessDocument,
  type Collection,
  type Document as LoomDocument,
  type DocumentDetail,
  type DocumentPage,
  type DocumentSearch,
  type SnippetRange,
} from "../../api/generated/core.ts";

type Selection = number | "starred" | "duplicates";
type Sort = NonNullable<DocumentSearch["sort"]>;
const sorts = [
  ["relevance", "Relevance"],
  ["recent", "Newest first"],
  ["oldest", "Oldest first"],
  ["title", "Title A–Z"],
] as const satisfies ReadonlyArray<readonly [Sort, string]>;

const client = new QueryClient({
  defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
});

function readStars(): number[] {
  try {
    const ids: unknown = JSON.parse(localStorage.getItem("loom.stars") ?? "[]");
    return Array.isArray(ids) ? ids.filter(Number.isSafeInteger) : [];
  } catch {
    return [];
  }
}

type HighlightProps = { text: string; q: string; passage?: SnippetRange };

function Highlight({ text, q, passage }: HighlightProps) {
  const pattern = queryPattern(q);
  if (!pattern || !text) return text;
  const parts = text
    .split(pattern)
    .map((s, i) => (i % 2 ? <mark key={i}>{s}</mark> : s));
  return passage ? <span className="search-passage">{parts}</span> : parts;
}

function refresh(matchesChanged = false) {
  client.invalidateQueries({ queryKey: ["documents"] });
  client.invalidateQueries({ queryKey: ["collections"] });
  // An upload finishing OCR can add a match to an already open document.
  if (matchesChanged) client.invalidateQueries({ queryKey: ["document"] });
}

// Keep observing uploads and edits even when the reader closes and the
// user switches to an empty smart collection before indexing finishes.
function useUploads(first: DocumentPage | undefined) {
  const [processing, setProcessing] = useState(
    () => new Map<number, PendingUpload>()
  );
  const summaries = useUploadStatus(first, processing);
  function remove(ids: number[]) {
    setProcessing((current) => {
      if (!current.size) return current;
      const next = new Map(current);
      for (const id of ids) next.delete(id);
      return next;
    });
  }
  useEffect(() => {
    const finished = [...processing.keys()].filter(
      (id) => summaries.has(id) && !activity(summaries.get(id))
    );
    if (finished.length) {
      remove(finished);
      refresh(finished.some((id) => summaries.get(id)?.duplicate_count));
    }
  }, [summaries, processing]);
  function track(doc: DocumentDetail, filename: string, reprocessing = false) {
    rememberDetail(doc);
    if (activity(doc)) {
      setProcessing((current) => {
        if (doc.upload_duplicate && current.has(doc.id)) return current;
        return new Map(current).set(doc.id, {
          filename: doc.upload_duplicate ? undefined : filename,
          // The current revision stays readable until the replacement is
          // ready. A cached row for it cannot confirm this job finished.
          revision: reprocessing ? null : doc.revision,
        });
      });
    }
    refresh(Boolean(doc.duplicate_matches?.length));
  }
  return {
    added(doc: DocumentDetail, filename: string) {
      showUpload(client, doc);
      track(doc, filename);
    },
    edited(doc: DocumentDetail, reprocessing: boolean) {
      track(doc, doc.title, reprocessing);
    },
    title(doc: LoomDocument) {
      // A local label while Core is generating the title. Never send the
      // file name as a user-supplied title or suppress the AI suggestion.
      if (doc.status === "processing" && doc.title === "Processing document")
        return processing.get(doc.id)?.filename || doc.title;
      return doc.title;
    },
    deleted: remove,
  };
}

function App() {
  const [input, setInput] = useState(""),
    [q, search] = useState(""),
    [selected, filter] = useState<Selection>();
  const starred = selected === "starred";
  const duplicates = selected === "duplicates";
  const [stars, setStars] = useState(readStars),
    [sort, order] = useState<Sort>("recent"),
    [mode, view] = useState<ViewMode>("grid");
  const [doc, open] = useState<LoomDocument | null>(null),
    [menu, nav] = useState(false),
    [total, setTotal] = useState<number>(),
    [duplicateTotal, setDuplicateTotal] = useState(0);
  const [uploading, setUploading] = useState(false);
  const [deletedIds, setDeletedIds] = useState<number[]>([]);
  const [editor, edit] = useState<Collection | "new" | null>(null);
  const [merging, merge] = useState<LoomDocument | true | null>(null);
  const [draft, setDraft] = useState(false);
  const [saving, setSaving] = useState(false);
  const collections = useCollections();
  const active = collections.data?.collections.find(
    (item) => item.id === selected
  );
  const collection = active?.id;
  const [metrics, showMetrics] = useState(false);
  const [workflows, showWorkflows] = useState(false);
  const results = useRef<HTMLElement>(null);
  const box = useRef<HTMLInputElement>(null);
  useEffect(() => {
    const t = setTimeout(() => {
      if (input.trim() !== q) {
        search(input.trim());
        order(input.trim() ? "relevance" : "recent");
      }
    }, 220);
    return () => clearTimeout(t);
  }, [input, q]);
  useEffect(() => {
    function keys(e: KeyboardEvent) {
      if (doc || uploading || metrics || workflows || editor || merging) return;
      if (
        (e.key === "/" && document.activeElement !== box.current) ||
        ((e.metaKey || e.ctrlKey) && e.key === "k")
      ) {
        e.preventDefault();
        box.current?.focus();
        box.current?.select();
      }
      if (e.key === "Escape") {
        nav(false);
        write("");
      }
    }
    window.addEventListener("keydown", keys);
    return () => window.removeEventListener("keydown", keys);
  }, [doc, uploading, metrics, workflows, editor, merging]);
  useEffect(() => {
    if (!draft) return;
    function protect(e: BeforeUnloadEvent) {
      e.preventDefault();
      e.returnValue = true;
    }
    window.addEventListener("beforeunload", protect);
    return () => window.removeEventListener("beforeunload", protect);
  }, [draft]);
  const params: DocumentSearch = {
    q,
    collection,
    sort,
    semantic: Boolean(q),
  };
  if (starred) params.ids = stars.join(",") || "0";
  if (duplicates) params.duplicates = true;
  const { data, error, refetch } = useDocuments(params);
  const uploads = useUploads(data);
  function switchReader(next: LoomDocument | null) {
    if (next && next.id === doc?.id) return true;
    if (saving || (draft && !window.confirm("Discard unsaved page changes?")))
      return false;
    setDraft(false);
    open(next);
    return true;
  }
  async function updateDocument(
    { id, revision }: LoomDocument,
    change: DocumentChange
  ) {
    const reprocess = "reprocess" in change;
    if (!reprocess) setSaving(true);
    try {
      let updated: DocumentDetail;
      if (reprocess) {
        updated = await reprocessDocument({ id, revision });
      } else {
        if (!revision)
          throw new Error("Reload the document before editing its pages.");
        updated = await editDocumentPages({
          id,
          revision,
          pages: change.pages,
        });
      }
      const queryKey = ["document", id];
      await client.cancelQueries({ queryKey });
      client.setQueryData(queryKey, updated);
      if (!reprocess) {
        open(updated);
        setDraft(false);
      }
      uploads.edited(updated, reprocess);
    } finally {
      if (!reprocess) setSaving(false);
    }
  }
  const track = useSearchLatency(params, data, error, results);
  function write(value: string) {
    track(value.trim());
    setInput(value);
  }
  useEffect(() => {
    if (!data) return;
    if (!selected && !q) setTotal(data.total);
    setDuplicateTotal(data.duplicate_total ?? 0);
  }, [data, selected, q]);
  useLayoutEffect(() => {
    window.scrollTo(0, 0);
  }, [q, selected, sort]);
  function select(id?: Selection) {
    filter(id);
    window.scrollTo(0, 0);
    nav(false);
  }
  function saveStars(next: number[]) {
    setStars(next);
    try {
      localStorage.setItem("loom.stars", JSON.stringify(next));
    } catch {}
  }
  function forgetDocuments(ids: number[]) {
    if (!ids.length) return;
    forgetReaders(ids);
    const removed = new Set(ids);
    saveStars(stars.filter((id) => !removed.has(id)));
    setTotal((n) => (n == null ? n : Math.max(0, n - ids.length)));
    setDeletedIds(ids);
    uploads.deleted(ids);
    client.removeQueries({
      queryKey: ["document"],
      predicate: ({ queryKey }) =>
        typeof queryKey[1] === "number" && removed.has(queryKey[1]),
    });
    // Refetch affected windows from their offsets instead of leaving gaps.
    client.resetQueries(pagesContaining((doc) => removed.has(doc.id)));
  }
  function onDeleted(removed: LoomDocument) {
    open((current) => (current?.id === removed.id ? null : current));
    forgetDocuments([removed.id]);
    refresh();
  }
  function star(d: LoomDocument) {
    const saved = stars.includes(d.id);
    function toggle() {
      const next = saved ? stars.filter((i) => i !== d.id) : [...stars, d.id];
      saveStars(next);
    }
    return (
      <Btn
        className={"star " + (saved ? "saved" : "")}
        label={saved ? "Remove from starred" : "Add to starred"}
        aria-pressed={saved}
        onClick={toggle}
      >
        <Star fill={saved ? "currentColor" : "none"} />
      </Btn>
    );
  }
  function reset() {
    write("");
    search("");
    select();
    order("recent");
  }
  return (
    <div>
      {menu && (
        <button
          className="shade"
          aria-label="Dismiss navigation"
          onClick={() => nav(false)}
        />
      )}
      <aside className={menu ? "open" : ""}>
        <button className="brand" onClick={reset}>
          <svg viewBox="0 0 36 36" fill="currentColor">
            {[0, 1, 2].map((i) => (
              <path
                key={i}
                transform={"translate(" + i * 10 + " 0)"}
                d="M2 10 Q2 8 4 7 L10 3 L10 25 Q10 27 8 28 L2 32Z"
              />
            ))}
          </svg>
          Loom
        </button>
        <nav>
          <button
            className={!selected ? "selected" : ""}
            onClick={() => select()}
          >
            <Files />
            All documents <span>{total}</span>
          </button>
          <button
            className={starred ? "selected" : ""}
            onClick={() => select("starred")}
          >
            <Star />
            Starred <span>{stars.length}</span>
          </button>
          {(duplicateTotal > 0 || duplicates) && (
            <button
              className={duplicates ? "selected" : ""}
              aria-current={duplicates ? "page" : undefined}
              onClick={() => select("duplicates")}
            >
              <Copy />
              Duplicates <span>{duplicateTotal}</span>
            </button>
          )}
          <CollectionNav
            query={collections}
            selected={collection}
            select={select}
            create={() => edit("new")}
          />
        </nav>
        <footer>
          <button
            aria-haspopup="dialog"
            onClick={() => {
              nav(false);
              showWorkflows(true);
            }}
          >
            <Workflow />
            Workflows
          </button>
          <button
            aria-haspopup="dialog"
            onClick={() => {
              nav(false);
              showMetrics(true);
            }}
          >
            <Activity />
            Development metrics
          </button>
        </footer>
      </aside>
      <main>
        <header className="top">
          <Btn
            label="Open navigation"
            className="mobile"
            onClick={() => nav(true)}
          >
            <Menu />
          </Btn>
          <div className="search">
            <Search />
            <input
              ref={box}
              aria-label="Search documents"
              value={input}
              maxLength={200}
              placeholder="Search documents"
              onChange={(e) => write(e.target.value)}
            />
            {input ? (
              <Btn
                label="Clear search"
                onClick={() => {
                  write("");
                  box.current?.focus();
                }}
              >
                <X />
              </Btn>
            ) : (
              <kbd>⌘ K</kbd>
            )}
          </div>
          <Btn
            className="merge-action"
            label="Merge documents"
            aria-haspopup="dialog"
            onClick={() => merge(true)}
          >
            <Combine /> <span>Merge</span>
          </Btn>
          <button
            className="primary upload"
            aria-label="Upload document"
            onClick={() => setUploading(true)}
          >
            <Upload />
            <span>Upload</span>
          </button>
        </header>
        <section ref={results}>
          <div className="heading">
            <div className="result-title">
              <h1>
                {q
                  ? "Search results"
                  : starred
                    ? "Starred"
                    : duplicates
                      ? "Duplicates"
                      : active?.name || "All documents"}{" "}
                {data && <span>{data.total}</span>}
              </h1>
              {active && !q && (
                <Btn
                  label="Edit collection"
                  aria-haspopup="dialog"
                  onClick={() => edit(active)}
                >
                  <Pencil />
                </Btn>
              )}
              {!!active?.pending && (
                <span role="status" className="matching">
                  <LoaderCircle className="spin" /> Matching documents…
                </span>
              )}
            </div>
            <div className="actions">
              <label>
                <ArrowDownUp />
                <select
                  aria-label="Sort documents"
                  value={sort}
                  onChange={(e) => {
                    const next = sorts.find(
                      ([key]) => key === e.currentTarget.value
                    );
                    if (next) order(next[0]);
                  }}
                >
                  {sorts.map(
                    ([key, label]) =>
                      (q || key !== "relevance") && (
                        <option key={key} value={key}>
                          {label}
                        </option>
                      )
                  )}
                </select>
                <ChevronDown />
              </label>
              <div className="switch">
                {(["grid", "list"] as const).map((m) => (
                  <Btn
                    key={m}
                    aria-pressed={mode === m}
                    className={mode === m ? "active" : ""}
                    label={m === "grid" ? "Grid view" : "List view"}
                    onClick={() => view(m)}
                  >
                    {m === "grid" ? <LayoutGrid /> : <List />}
                  </Btn>
                ))}
              </div>
            </div>
          </div>
          {q && data && data.indexed_chunks < data.total_chunks && (
            <div className="indexed">
              Indexing passages · {data.indexed_chunks.toLocaleString()} /{" "}
              {data.total_chunks.toLocaleString()}
            </div>
          )}
          {q && (active || starred || duplicates) && (
            <button className="chip" onClick={() => select()}>
              {active?.name || (duplicates ? "Duplicates" : "Starred")}
              <X />
            </button>
          )}
          {error && !data ? (
            <div className="empty">
              <RefreshCw />
              <span role="alert">{error.message}</span>
              <button onClick={() => refetch()}>Try again</button>
            </div>
          ) : !data ? (
            <div className="empty">Loading documents…</div>
          ) : !data.total ? (
            <div className="empty">
              <Inbox />
              {duplicates && !q
                ? "No duplicates found."
                : q || (!starred && !active)
                  ? "No documents found."
                  : starred
                    ? "Star documents to find them here."
                    : active?.pending
                      ? "Matches will appear here."
                      : active?.description
                        ? "No matching documents yet."
                        : "Open a document and choose Manage collections to add it here."}
              <button onClick={reset}>View all documents</button>
            </div>
          ) : (
            <DocumentWindow
              key={JSON.stringify(params)}
              first={data}
              params={params}
              mode={mode}
            >
              {(d) => (
                <>
                  <button className="document" onClick={() => open(d)}>
                    {mode === "grid" ? (
                      <div className="preview">
                        <Sheet key={d.revision} d={d} />
                        <span className="badge">
                          {format(d)}
                          {d.pages
                            ? " · " +
                              d.pages +
                              " " +
                              (d.pages === 1 ? "page" : "pages")
                            : ""}
                        </span>
                      </div>
                    ) : (
                      <div className="file">
                        <FileText />
                      </div>
                    )}
                    <div className="info">
                      <strong title={uploads.title(d)}>
                        <Highlight text={uploads.title(d)} q={q} />
                      </strong>
                      <Status doc={d} />
                      {q && d.snippet && (
                        <p>
                          <Highlight
                            text={previewText(d)}
                            q={q}
                            passage={d.snippet_range}
                          />
                        </p>
                      )}
                      <small>
                        <time>{date(d.date)}</time>
                        <DuplicateCount count={d.duplicate_count} />
                      </small>
                    </div>
                  </button>
                  {star(d)}
                </>
              )}
            </DocumentWindow>
          )}
        </section>
      </main>
      {editor && (
        <CollectionEditor
          item={editor === "new" ? null : editor}
          close={() => edit(null)}
          onSaved={(saved) => {
            edit(null);
            if (!saved || editor === "new") reset();
            if (saved) select(saved.id);
            if (saved && editor !== "new") {
              client.invalidateQueries({
                queryKey: ["documents", { collection: saved.id }],
              });
            }
          }}
        />
      )}
      {metrics && <Metrics close={() => showMetrics(false)} />}
      {workflows && <Workflows close={() => showWorkflows(false)} />}
      <Uploads
        readerId={doc?.id}
        deletedIds={deletedIds}
        showForm={uploading}
        close={() => setUploading(false)}
        onAdded={uploads.added}
        onOpen={switchReader}
        onSubmitted={reset}
      />
      {doc && (
        <Reader
          key={doc.id}
          d={doc}
          title={uploads.title}
          onOpen={switchReader}
          onRefresh={() => refresh(true)}
          updateDocument={updateDocument}
          {...{ star, q, onDeleted, collections, merge, draft, setDraft }}
          close={() => switchReader(null)}
        />
      )}
      {merging && (
        <MergeDocuments
          initial={merging === true ? null : merging}
          close={() => merge(null)}
          onMerged={(combined, removed) => {
            merge(null);
            reset();
            forgetDocuments(removed);
            uploads.added(combined, combined.title);
            open(combined);
          }}
        />
      )}
    </div>
  );
}
const root = document.getElementById("root");
if (!root) throw new Error("Missing app root");
createRoot(root).render(
  <QueryClientProvider client={client}>
    <App />
  </QueryClientProvider>
);
