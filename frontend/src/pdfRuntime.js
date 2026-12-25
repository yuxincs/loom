import {
  AnnotationType,
  GlobalWorkerOptions,
  PDFDataRangeTransport,
  TextLayer,
  getDocument,
} from "pdfjs-dist/legacy/build/pdf.mjs";
import worker from "pdfjs-dist/legacy/build/pdf.worker.min.mjs?url";
import { pdfSource } from "./readerCache.js";

GlobalWorkerOptions.workerSrc = worker;
const resources = new URL(
  import.meta.env.DEV ? "/node_modules/pdfjs-dist/" : "/pdfjs/",
  location.href
).href;

const rangeChunkSize = 256 * 1024;

export async function openPdf(id, revision, signal, fail) {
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
export function paint(page, width, pixels, text, fail) {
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
    viewport.scale * page.userUnit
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

async function linkTarget(pdf, { url, dest }) {
  if (url && /^(https?:\/\/|mailto:)/i.test(url)) return { href: url };
  if (typeof dest === "string") dest = await pdf.getDestination(dest);
  if (!Array.isArray(dest) || dest[0] == null) return null;
  const index = Number.isInteger(dest[0])
    ? dest[0]
    : await pdf.getPageIndex(dest[0]);
  if (index >= 0 && index < pdf.numPages) return { source: index + 1 };
  return null;
}

export async function readLinks(pdf, page) {
  const annotations = await page.getAnnotations({ intent: "display" });
  const view = page.getViewport({ scale: 1, rotation: 0 });
  const links = annotations.filter(
    (a) => a.annotationType === AnnotationType.LINK
  );
  const results = await Promise.all(
    links.map(async (a) => {
      const target = await linkTarget(pdf, a).catch(() => null);
      if (!target || !a.rect) return null;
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
  return results.filter(Boolean);
}
