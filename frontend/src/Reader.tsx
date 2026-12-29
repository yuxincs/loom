import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { queryOptions, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Combine,
  Download,
  RefreshCw,
  RotateCcw,
  X,
  ZoomIn,
  ZoomOut,
} from "lucide-react";
import {
  deleteDocument,
  downloadDocumentUrl,
  getDocument,
  type Document as LoomDocument,
  type DocumentDetail,
  type DownloadDocumentParams,
} from "../../api/generated/core.ts";
import PdfReader from "./PdfReader";
import DeletePopup from "./DeletePopup";
import { Btn, Sheet, Status, date, preview } from "./DocumentDisplay";
import { DuplicateMatches } from "./Duplicates";
import { CollectionPicker, type useCollections } from "./Collections";
import { pagesContaining } from "./documentPage";
import { errorMessage } from "./errors";
import OcrPages, { splitOcrPages } from "./OcrPages";
import { locatePassage, revealPassage } from "./searchPassage";
import { cachedDetail, freshness, rememberDetail } from "./readerCache";
import { activity } from "./processing";

const wideReader = window.matchMedia("(min-width: 1100px)");

type DownloadProps = {
  doc: LoomDocument;
  variant?: DownloadDocumentParams["variant"];
};

function DownloadLink({ doc, variant }: DownloadProps) {
  const label = "Download " + (variant || "original");
  return (
    <a
      href={downloadDocumentUrl({
        id: doc.id,
        revision: doc.revision,
        variant,
      })}
      title={label}
      aria-label={label}
      download
    >
      <Download />
      {variant && (variant === "original" ? "Original" : "Modified")}
    </a>
  );
}

function documentQuery(id: number) {
  return queryOptions<DocumentDetail>({
    queryKey: ["document", id],
    queryFn: async ({ client, signal }) => {
      const doc = await getDocument({ id }, { signal });
      if (signal.aborted) return doc;
      rememberDetail(doc);
      // After an external change, the detail may be newer than the row we
      // opened. Refresh affected windows once so repeated opens remain hits.
      if (doc.detail_revision && !activity(doc))
        client.invalidateQueries(
          pagesContaining(
            (row) =>
              row.id === id && row.detail_revision !== doc.detail_revision
          ),
          { cancelRefetch: false }
        );
      return doc;
    },
    staleTime: ({ state }) =>
      state.data?.detail_revision && !activity(state.data) ? freshness : 1000,
    refetchOnWindowFocus: true,
    refetchInterval: ({ state }) => (activity(state.data) ? 3000 : false),
    gcTime: 0,
  });
}

export type DocumentChange = { reprocess: true } | { pages: number[] };

type ReaderProps = {
  d: LoomDocument | DocumentDetail;
  title: (doc: LoomDocument) => string;
  close: () => void;
  q: string;
  star: (doc: LoomDocument) => ReactNode;
  onDeleted: (doc: LoomDocument) => void;
  collections: ReturnType<typeof useCollections>;
  merge: (doc: LoomDocument) => void;
  onOpen: (doc: DocumentDetail) => void;
  onRefresh: () => void;
  draft: boolean;
  setDraft: (editing: boolean) => void;
  updateDocument: (doc: LoomDocument, change: DocumentChange) => Promise<void>;
};

export default function Reader({
  d: initial,
  title,
  close,
  q,
  star,
  onDeleted,
  collections,
  merge,
  onOpen,
  onRefresh,
  draft,
  setDraft,
  updateDocument,
}: ReaderProps) {
  const client = useQueryClient();
  const [saved] = useState(() => cachedDetail(initial));
  const { data, error, refetch } = useQuery({
    ...documentQuery(initial.id),
    initialData: saved ?? ("content" in initial ? initial : undefined),
    initialDataUpdatedAt: saved ? undefined : 0,
    enabled: !draft,
  });
  const current = data || initial;
  // Keep the reader, its controls and the delete confirmation consistent
  // even when several untitled uploads are still waiting for OCR.
  const d = { ...current, title: title(current) };

  const ref = useRef<HTMLDialogElement>(null);
  const canPreview = preview(d);
  const [zoom, scale] = useState(100),
    [text, show] = useState(!canPreview || Boolean(q && initial.snippet_range));
  const [uncorrected, setUncorrected] = useState(false);
  const corrected = canPreview && Boolean(data?.page_corrections?.length);
  const original = (corrected && uncorrected) || undefined;

  const pdf = canPreview && d.mime === "application/pdf";
  const [wide, setWide] = useState(wideReader.matches);
  const split = pdf && wide;
  const pages = useMemo(
    () => (pdf && data ? splitOcrPages(data) : null),
    [pdf, data]
  );
  const passage = useMemo(
    () => (q ? locatePassage(initial, data) : null),
    [initial, data, q]
  );
  const transcript = (split || text) && (
    <OcrPages {...{ data, pages, q, passage, error, refetch }} />
  );
  const [submitting, setSubmitting] = useState(false);
  const [requestError, setRequestError] = useState("");
  const busy = submitting || Boolean(activity(d));
  async function runAgain() {
    setSubmitting(true);
    setRequestError("");
    try {
      await updateDocument(d, { reprocess: true });
    } catch (err) {
      setRequestError(errorMessage(err));
      refetch();
    } finally {
      setSubmitting(false);
    }
  }
  const editable = Boolean(
    pages && d.status === "ready" && d.revision && !busy
  );
  const editHint =
    !data || editable
      ? ""
      : busy
        ? "Waiting for processing"
        : !pages
          ? "Page boundaries unavailable"
          : "Editing unavailable";
  function renderPages(order: number[]) {
    if (!pages) return transcript;
    const preview = order.map((original, index) => ({
      ...pages[original - 1],
      page: index + 1,
    }));
    return (
      <OcrPages {...{ data, q, passage, error, refetch }} pages={preview} />
    );
  }

  useEffect(() => {
    const resize = () => setWide(wideReader.matches);
    wideReader.addEventListener("change", resize);
    return () => wideReader.removeEventListener("change", resize);
  }, []);

  useEffect(() => {
    const dialog = ref.current;
    if (!dialog) return;
    dialog.showModal();
    dialog
      .querySelector<HTMLElement>(".reader-pages")
      ?.focus({ preventScroll: true });
    document.body.style.overflow = "hidden";
    return () => {
      document.body.style.overflow = "";
    };
  }, []);
  useEffect(() => {
    if (!passage) return;
    return revealPassage(ref.current);
  }, [passage?.start, passage?.end]);

  const controls = (
    <>
      {!split && (
        <div className="switch">
          <button
            disabled={!canPreview}
            className={!text ? "active" : ""}
            aria-pressed={!text}
            onClick={() => show(false)}
          >
            Original
          </button>
          <button
            className={text ? "active" : ""}
            aria-pressed={text}
            onClick={() => show(true)}
          >
            OCR text
          </button>
        </div>
      )}
      {(!text || split) && (
        <div className="zoom">
          <Btn
            label="Zoom out"
            disabled={zoom <= 50}
            onClick={() => scale(zoom - 25)}
          >
            <ZoomOut />
          </Btn>
          <Btn label="Reset zoom" onClick={() => scale(100)}>
            {zoom}%
          </Btn>
          <Btn
            label="Zoom in"
            disabled={zoom >= 200}
            onClick={() => scale(zoom + 25)}
          >
            <ZoomIn />
          </Btn>
        </div>
      )}
    </>
  );

  return (
    <dialog
      ref={ref}
      className={split ? "split-reader" : undefined}
      aria-label="Document reader"
      onCancel={(e) => {
        e.preventDefault();
        if (e.target === ref.current) close();
      }}
      onClick={(e) => {
        if (e.target === ref.current) close();
      }}
    >
      <div className="reader">
        <header>
          <div className="title">
            <h2>{d.title}</h2>
            <small>{date(d.date)}</small>
          </div>
          <DuplicateMatches
            matches={data?.duplicate_matches}
            disabled={draft}
            load={(id) =>
              cachedDetail({ id }) ?? client.fetchQuery(documentQuery(id))
            }
            onOpen={onOpen}
            refresh={onRefresh}
          />
          <Status doc={d} />
          {d.original && (
            <Btn
              label="Reprocess"
              title="Reprocess document and replace its title"
              className="reprocess"
              disabled={draft || busy}
              onClick={runAgain}
            >
              <RefreshCw className={submitting ? "spin" : undefined} />
              <span>Reprocess</span>
            </Btn>
          )}
          {corrected && (
            <Btn
              className="orientation-toggle"
              label="Original orientation"
              title={
                original
                  ? "Show corrected orientation"
                  : "Show original orientation"
              }
              aria-pressed={!!original}
              onClick={() => {
                setUncorrected(!uncorrected);
                if (!split) show(false);
              }}
            >
              <RotateCcw />
            </Btn>
          )}
          {star(d)}
          <CollectionPicker doc={d} query={collections} />
          {canPreview && d.status === "ready" && d.revision && (
            <Btn
              label="Merge documents"
              aria-haspopup="dialog"
              disabled={draft || busy}
              onClick={() => merge(d)}
            >
              <Combine />
            </Btn>
          )}
          {d.original &&
            (d.modified ? (
              <div className="download-versions">
                <DownloadLink doc={d} variant="original" />
                <DownloadLink doc={d} variant="modified" />
              </div>
            ) : (
              <DownloadLink doc={d} />
            ))}
          <DeletePopup
            key={d.id}
            label="Delete document"
            note={`Loom will permanently delete “${d.title}”, including its stored original and any edits.`}
            disabled={draft}
            onDelete={async () => {
              await deleteDocument({ id: d.id });
              onDeleted(d);
            }}
          />
          <Btn label="Close reader" onClick={close}>
            <X />
          </Btn>
        </header>
        {requestError && (
          <div className="reader-error" role="alert">
            {requestError}
          </div>
        )}
        {pdf ? (
          <PdfReader
            key={d.revision}
            revision={d.revision}
            onStale={refetch}
            original={original}
            corrections={data?.page_corrections}
            editable={editable}
            editHint={editHint}
            renderPages={renderPages}
            onEditingChange={setDraft}
            onSavePages={(pages) => updateDocument(d, { pages })}
            id={d.id}
            count={d.pages || pages?.length || 1}
            zoom={zoom}
            hidden={text && !split}
            split={split}
            mapped={Boolean(pages)}
            transcript={transcript}
          >
            {controls}
          </PdfReader>
        ) : (
          <>
            <div className="tools">{controls}</div>
            {text ? (
              <div
                className="canvas"
                role="region"
                aria-label="OCR text"
                tabIndex={0}
              >
                {transcript}
              </div>
            ) : (
              <div className="canvas">
                <div
                  className="paper"
                  style={{ width: zoom + "%", maxWidth: zoom * 8 + "px" }}
                >
                  <Sheet
                    key={`${d.revision}:${!!original}`}
                    big
                    d={d}
                    original={original}
                  />
                </div>
              </div>
            )}
          </>
        )}
      </div>
    </dialog>
  );
}
