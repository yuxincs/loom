import {
  downloadDocumentUrl,
  type Document as LoomDocument,
  type DocumentDetail,
} from "../../api/generated/core.ts";
import { activity } from "./processing";
import { forgetThumbnails } from "./ThumbnailImage";

type PdfRange = { bytes: Uint8Array<ArrayBuffer>; length: number };

type CacheEntry = {
  revision?: string;
  detail?: DocumentDetail;
  checked: number;
  textBytes: number;
  pdfBytes: number;
  ranges: Map<string, PdfRange>;
};

// One library per tab. Share a single recency order and memory budget between
// the transcript and the PDF. Never retain workers, page canvases or DOM nodes.
const entries = new Map<number, CacheEntry>();
const capacity = 16;
const budget = 64 * 1024 * 1024;
export const freshness = 5 * 60 * 1000;

function trim() {
  let bytes = 0;
  for (const item of entries.values()) bytes += item.textBytes + item.pdfBytes;
  for (const [id, item] of entries) {
    if (entries.size <= capacity && bytes <= budget) break;
    bytes -= item.textBytes + item.pdfBytes;
    entries.delete(id);
  }
}

function visit(id: number, revision?: string) {
  let item = entries.get(id);
  if (!item || item.revision !== revision)
    item = {
      revision,
      checked: 0,
      textBytes: 0,
      pdfBytes: 0,
      ranges: new Map(),
    };
  entries.delete(id);
  if (revision) entries.set(id, item);
  trim();
  return item;
}

function dropText(item: CacheEntry) {
  item.detail = undefined;
  item.textBytes = 0;
}

export function forgetPdf(id: number, revision?: string) {
  const item = entries.get(id);
  if (item && item.revision === revision) {
    item.ranges.clear();
    item.pdfBytes = 0;
  }
}

export function forgetReaders(ids: readonly number[]) {
  for (const id of ids) {
    entries.delete(id);
    forgetThumbnails(id);
  }
  for (const item of entries.values()) {
    if (item.detail?.duplicate_matches?.some((d) => ids.includes(d.id)))
      dropText(item);
  }
}

// A newly fetched window can validate or invalidate a detail. Merely
// scrolling past a document must never promote it or populate the cache.
export function checkSummaries(
  rows: readonly LoomDocument[],
  changed: (id: number) => void
) {
  for (const doc of rows) {
    forgetThumbnails(doc.id, doc.original ? doc.revision : undefined);
    const item = entries.get(doc.id);
    if (!item) continue;
    if (item.revision !== doc.revision || (!doc.original && item.pdfBytes)) {
      entries.delete(doc.id);
      changed(doc.id);
    } else if (item.detail) {
      if (doc.detail_revision !== item.detail.detail_revision) {
        dropText(item);
        changed(doc.id);
      } else item.checked = Date.now();
    }
  }
}

export function cachedDetail({
  id,
  revision,
  detail_revision,
}: Pick<LoomDocument, "id" | "revision" | "detail_revision">) {
  const item = entries.get(id);
  if (!item?.detail || Date.now() - item.checked >= freshness) return;
  // The duplicate picker knows just an ID. A list row also supplies both
  // versions. Never accept a known mismatch, even within the freshness window.
  if (revision != null && revision !== item.revision) return;
  if (
    detail_revision != null &&
    detail_revision !== item.detail.detail_revision
  )
    return;
  return visit(id, item.revision).detail;
}

export function rememberDetail(doc: DocumentDetail) {
  forgetThumbnails(doc.id, doc.original ? doc.revision : undefined);
  const previous = entries.get(doc.id);
  if (previous && previous.revision !== doc.revision) entries.delete(doc.id);
  else if (previous) dropText(previous);
  if (
    !doc.detail_revision ||
    !doc.revision ||
    doc.status !== "ready" ||
    activity(doc) ||
    typeof doc.content !== "string" ||
    doc.content.length * 2 > budget
  )
    return;
  const { upload_duplicate, content, ...metadata } = doc;
  const size = (content.length + JSON.stringify(metadata).length) * 2;
  if (size > budget) return;
  const item = visit(doc.id, doc.revision);
  if (size + item.pdfBytes > budget) forgetPdf(doc.id, doc.revision);
  item.detail = { ...metadata, content };
  item.checked = Date.now();
  item.textBytes = size;
  trim();
}

// Keep exactly the byte ranges the reader needs, including for large PDFs.
// PDF.js transfers the returned ArrayBuffer to a worker, detaching it.
// Always give the worker its own copy and only store complete responses.
export function pdfSource(
  id: number,
  revision: string | undefined,
  signal: AbortSignal
) {
  const item = visit(id, revision);
  const url = downloadDocumentUrl({ id, revision });
  return async (begin: number, end: number): Promise<PdfRange> => {
    const key = `${begin}-${end}`;
    const cached = item.ranges.get(key);
    if (cached) return { bytes: cached.bytes.slice(), length: cached.length };

    const response = await fetch(url, {
      headers: { Range: `bytes=${begin}-${end - 1}` },
      signal,
    });
    if (!response.ok)
      throw Object.assign(new Error("Could not read PDF"), {
        status: response.status,
      });
    const bytes = new Uint8Array(await response.arrayBuffer());
    signal.throwIfAborted();
    let length = bytes.length;
    if (response.status === 206) {
      const range = /^bytes (\d+)-(\d+)\/(\d+)$/i.exec(
        response.headers.get("Content-Range") ?? ""
      );
      length = Number(range?.[3]);
      if (
        !range ||
        !Number.isSafeInteger(length) ||
        Number(range[1]) !== begin ||
        Number(range[2]) + 1 !== Math.min(end, length) ||
        bytes.length !== Math.min(end, length) - begin
      )
        throw new Error("Incomplete PDF range");
    } else if (response.status !== 200 || begin !== 0) {
      throw new Error("Unexpected PDF response");
    }
    // An edit, deletion or eviction can happen while a fetch is pending.
    if (
      entries.get(id) === item &&
      !item.ranges.has(key) &&
      item.pdfBytes + item.textBytes + bytes.length <= budget
    ) {
      item.ranges.set(key, { bytes: bytes.slice(), length });
      item.pdfBytes += bytes.length;
      trim();
    }
    return { bytes, length };
  };
}
