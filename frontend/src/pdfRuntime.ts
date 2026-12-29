import {
  AnnotationType,
  GlobalWorkerOptions,
  PDFDataRangeTransport,
  type PDFDocumentProxy,
  type PDFPageProxy,
  TextLayer,
  getDocument,
} from "pdfjs-dist/legacy/build/pdf.mjs";
import worker from "pdfjs-dist/legacy/build/pdf.worker.min.mjs?url";
import type { CSSProperties } from "react";
import { pdfSource } from "./readerCache";

GlobalWorkerOptions.workerSrc = worker;
const resources = new URL(
  import.meta.env.DEV ? "/node_modules/pdfjs-dist/" : "/pdfjs/",
  location.href
).href;

const rangeChunkSize = 256 * 1024;

export async function openPdf(
  id: number,
  revision: string | undefined,
  signal: AbortSignal,
  fail: (error: unknown) => void
) {
  const read = pdfSource(id, revision, signal);
  const { bytes, length } = await read(0, rangeChunkSize);
  signal.throwIfAborted();
  let source;
  if (bytes.length === length) {
    source = { data: bytes };
  } else {
    // Only the prefix is available progressively. Let PDF.js request the
    // cross-reference table and visible sheets as needed, including on hits.
    const range = new PDFDataRangeTransport(length, bytes, true);
    range.requestDataRange = (begin, end) => {
      read(begin, end)
        .then((block) => {
          if (signal.aborted) return;
          if (block.length !== length || block.bytes.length !== end - begin)
            throw new Error("PDF changed during download");
          range.onDataRange(begin, block.bytes);
        })
        .catch(fail);
    };
    source = { range };
  }
  return getDocument({
    ...source,
    disableStream: true,
    disableAutoFetch: true,
    rangeChunkSize,
    cMapUrl: resources + "cmaps/",
    standardFontDataUrl: resources + "standard_fonts/",
    iccUrl: resources + "iccs/",
    wasmUrl: resources + "wasm/",
  });
}

// All three layers share unrotated page coordinates. The outer surface
// applies the PDF rotation and any Loom scan correction in one transform.
export function paint(
  page: PDFPageProxy,
  width: number,
  pixels: HTMLElement,
  text: HTMLElement,
  fail: (failed: boolean) => void
) {
  const base = page.getViewport({ scale: 1, rotation: 0 });
  const viewport = base.clone({ scale: width / base.width });
  // Bound the backing store on large sheets and high-density displays.
  const density = Math.min(
    Math.max(devicePixelRatio, 1.5),
    Math.sqrt(12_000_000 / (width * viewport.height)),
    8192 / Math.max(width, viewport.height)
  );
  const canvas = document.createElement("canvas");
  canvas.width = Math.ceil(width * density);
  canvas.height = Math.ceil(viewport.height * density);
  canvas.setAttribute("aria-hidden", "true");
  let cancelled = false;
  const task = page.render({
    canvas,
    viewport,
    transform: [density, 0, 0, density, 0, 0],
  });
  // Keep the previous frame visible during a zoom or resize.
  task.promise.then(
    () => {
      if (!cancelled) pixels.replaceChildren(canvas);
    },
    () => {
      if (!cancelled) fail(true);
    }
  );

  const container = document.createElement("div");
  container.className = "textLayer";
  container.style.setProperty(
    "--total-scale-factor",
    String(viewport.scale * page.userUnit)
  );
  text.replaceChildren(container);
  const layer = new TextLayer({
    container,
    viewport,
    textContentSource: page.streamTextContent({ includeMarkedContent: true }),
  });
  // A damaged or missing text layer should never hide a readable original.
  layer.render().catch(() => container.remove());
  return () => {
    cancelled = true;
    task.cancel();
    layer.cancel();
  };
}

// PDF.js leaves annotation data untyped. Resolve only display links and
// check the first destination entry before treating it as a page reference.
type Annotation = {
  annotationType: number;
  id: string;
  rect?: [number, number, number, number];
  url?: string;
  dest?: unknown;
};
type LinkTarget = { href: string } | { source: number };
export type PdfLink = LinkTarget & { id: string; style: CSSProperties };

function isPageRef(ref: unknown): ref is NonNullable<PDFPageProxy["ref"]> {
  return (
    typeof ref === "object" &&
    ref !== null &&
    "num" in ref &&
    typeof ref.num === "number" &&
    "gen" in ref &&
    typeof ref.gen === "number"
  );
}

async function linkTarget(
  pdf: PDFDocumentProxy,
  { url, dest }: Annotation
): Promise<LinkTarget | null> {
  if (typeof url === "string" && /^(https?:\/\/|mailto:)/i.test(url))
    return { href: url };
  if (typeof dest === "string") dest = await pdf.getDestination(dest);
  const ref: unknown = Array.isArray(dest) ? dest[0] : null;
  let index: number;
  if (typeof ref === "number" && Number.isInteger(ref)) index = ref;
  else if (isPageRef(ref)) index = await pdf.getPageIndex(ref);
  else return null;
  if (index >= 0 && index < pdf.numPages) return { source: index + 1 };
  return null;
}

export async function readLinks(
  pdf: PDFDocumentProxy,
  page: PDFPageProxy
): Promise<PdfLink[]> {
  const annotations: Annotation[] = await page.getAnnotations({
    intent: "display",
  });
  const view = page.getViewport({ scale: 1, rotation: 0 });
  const links = annotations.filter(
    (a) => a.annotationType === AnnotationType.LINK
  );
  const results = await Promise.all(
    links.map(async (a) => {
      const target = await linkTarget(pdf, a).catch(() => null);
      if (!target || a.rect?.length !== 4 || !a.rect.every(Number.isFinite))
        return null;
      const [x1, y1] = view.convertToViewportPoint(a.rect[0], a.rect[1]);
      const [x2, y2] = view.convertToViewportPoint(a.rect[2], a.rect[3]);
      const style = {
        left: (100 * Math.min(x1, x2)) / view.width + "%",
        top: (100 * Math.min(y1, y2)) / view.height + "%",
        width: (100 * Math.abs(x2 - x1)) / view.width + "%",
        height: (100 * Math.abs(y2 - y1)) / view.height + "%",
      };
      return { id: a.id, style, ...target };
    })
  );
  return results.filter((link) => link !== null);
}
