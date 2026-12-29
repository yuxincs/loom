import { memo, useEffect, useRef, useState, type CSSProperties } from "react";
import type {
  PDFDocumentLoadingTask,
  PDFDocumentProxy,
  PDFPageProxy,
} from "pdfjs-dist/legacy/build/pdf.mjs";
import { RefreshCw } from "lucide-react";
import type { PageCorrection } from "../../api/generated/core.ts";
import type { PdfLink } from "./pdfRuntime";
import { forgetPdf } from "./readerCache";

type LoadedPdf = {
  pdf: PDFDocumentProxy;
  runtime: typeof import("./pdfRuntime");
};
type Session = LoadedPdf | { retry: () => void } | null;
type PageSize = { width: number; height: number; rotation: number };
type Navigation = { order: number[]; jump: (page: number) => void };

// A single worker and range reader serve the whole open document. Neither
// the worker nor PDF.js itself is needed on the library screen.
export function usePdf(
  id: number,
  revision: string | undefined,
  onStale: () => void
) {
  const [session, setSession] = useState<Session>(null);
  const [attempt, retry] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    let task: PDFDocumentLoadingTask | undefined;
    setSession(null);
    function close() {
      controller.abort();
      task?.destroy().catch(() => {});
    }
    function fail(error: unknown) {
      if (signal.aborted) return;
      close();
      forgetPdf(id, revision);
      setSession({ retry: () => retry(attempt + 1) });
      if (error instanceof Error && "status" in error && error.status === 409)
        onStale();
    }
    async function load() {
      const runtime = await import("./pdfRuntime");
      if (signal.aborted) return;
      task = await runtime.openPdf(id, revision, signal, fail);
      if (signal.aborted) return close();
      const pdf = await task.promise;
      if (!signal.aborted) setSession({ pdf, runtime });
    }
    load().catch(fail);
    return close;
  }, [id, revision, attempt, onStale]);
  return session;
}

function bounds(
  { width, height, rotation }: PageSize,
  correction?: PageCorrection
) {
  const angle =
    rotation + (correction?.clockwise || 0) + (correction?.deskew || 0);
  const radians = (angle * Math.PI) / 180;
  const cos = Math.abs(Math.cos(radians)),
    sin = Math.abs(Math.sin(radians));
  const w = width * cos + height * sin;
  const h = height * cos + width * sin;
  return {
    ratio: w / h,
    surface: {
      width: (100 * width) / w + "%",
      height: (100 * height) / h + "%",
      transform: `translate(-50%, -50%) rotate(${angle}deg)`,
    },
  };
}

type SurfaceProps = Navigation & {
  page: PDFPageProxy;
  session: LoadedPdf;
  style: CSSProperties;
  fail: (failed: boolean) => void;
};

function Surface({ page, session, style, fail, order, jump }: SurfaceProps) {
  const root = useRef<HTMLDivElement>(null),
    pixels = useRef<HTMLDivElement>(null),
    text = useRef<HTMLDivElement>(null);
  const [links, setLinks] = useState<PdfLink[]>([]);
  const { runtime, pdf } = session;

  useEffect(() => {
    if (!root.current) return;
    let stop: (() => void) | undefined;
    let lastWidth: number | undefined;
    const observer = new ResizeObserver(([entry]) => {
      if (!entry || !pixels.current || !text.current) return;
      const width = Math.round(entry.contentRect.width);
      if (!width || lastWidth === width) return;
      lastWidth = width;
      stop?.();
      stop = runtime.paint(page, width, pixels.current, text.current, fail);
    });
    observer.observe(root.current);
    return () => {
      observer.disconnect();
      stop?.();
    };
  }, [runtime, page, fail]);

  useEffect(() => {
    let closed = false;
    runtime
      .readLinks(pdf, page)
      .then((links) => {
        if (!closed) setLinks(links);
      })
      .catch(() => {});
    return () => {
      closed = true;
    };
  }, [runtime, pdf, page]);

  return (
    <div className="pdf-surface" style={style} ref={root}>
      <div ref={pixels} />
      <div ref={text} />
      <div className="pdf-links">
        {links.map((link) => {
          const { id, style } = link;
          if ("href" in link)
            return (
              <a
                key={id}
                style={style}
                href={link.href}
                aria-label={link.href}
                target="_blank"
                rel="noopener noreferrer"
              />
            );
          // Destinations refer to physical pages, including during an edit.
          const target = order.indexOf(link.source) + 1;
          return target ? (
            <a
              key={id}
              style={style}
              href={`#page=${target}`}
              aria-label={`Go to page ${target}`}
              onClick={(event) => {
                event.preventDefault();
                jump(target);
              }}
            />
          ) : null;
        })}
      </div>
    </div>
  );
}

type PageProps = Navigation & {
  session: Session;
  number: number;
  source: number;
  correction?: PageCorrection;
  render: boolean;
};

// Keep the measured box in the shared scroll layout after releasing a
// distant page, so mixed page sizes never collapse the scroll range.
export default memo(function PdfPage({
  session,
  number,
  source,
  order,
  jump,
  correction,
  render,
}: PageProps) {
  const [size, setSize] = useState({ width: 8.5, height: 11, rotation: 0 });
  const [page, setPage] = useState<PDFPageProxy | null>(null);
  const [failed, fail] = useState(false);
  const { ratio, surface } = bounds(size, correction);
  const loadedPdf = session && "pdf" in session ? session : null;
  const retry = session && "retry" in session ? session.retry : null;

  useEffect(() => {
    if (!render || !loadedPdf || failed) {
      setPage(null);
      return;
    }
    let closed = false;
    let loaded: PDFPageProxy | undefined;
    loadedPdf.pdf
      .getPage(source)
      .then((pdfPage) => {
        if (closed) return;
        loaded = pdfPage;
        const { width, height } = pdfPage.getViewport({
          scale: 1,
          rotation: 0,
        });
        setSize({ width, height, rotation: pdfPage.rotate });
        setPage(pdfPage);
      })
      .catch(() => {
        if (!closed) fail(true);
      });
    return () => {
      closed = true;
      loaded?.cleanup();
    };
  }, [render, loadedPdf, source, failed]);

  return (
    <div className="pdf-page" data-page={number} data-source-page={source}>
      <div className="paper" style={{ "--ratio": ratio }}>
        {render && (failed || retry) ? (
          <button className="pdf-retry" onClick={retry ?? (() => fail(false))}>
            <RefreshCw /> Retry page {number}
          </button>
        ) : render && page && loadedPdf ? (
          <Surface
            style={surface}
            session={loadedPdf}
            {...{ page, order, jump, fail }}
          />
        ) : null}
      </div>
    </div>
  );
});
