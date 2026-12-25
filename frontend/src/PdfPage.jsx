import React, { memo, useEffect, useRef, useState } from "react";
import { RefreshCw } from "lucide-react";
import { forgetPdf } from "./readerCache.js";

// A single worker and range reader serve the whole open document. Neither
// the worker nor PDF.js itself is needed on the library screen.
export function usePdf(id, revision, onStale) {
  const [session, setSession] = useState(null);
  const [attempt, retry] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    let task;
    setSession(null);
    function close() {
      controller.abort();
      task?.destroy().catch(() => {});
    }
    function fail(error) {
      if (signal.aborted) return;
      close();
      forgetPdf(id, revision);
      setSession({ retry: () => retry(attempt + 1) });
      if (error.status === 409) onStale();
    }
    async function load() {
      const runtime = await import("./pdfRuntime.js");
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

function bounds({ width, height, rotation }, correction) {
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

function Surface({ page, session, style, fail, order, jump }) {
  const root = useRef(null),
    pixels = useRef(null),
    text = useRef(null);
  const [links, setLinks] = useState([]);
  const { runtime, pdf } = session;

  useEffect(() => {
    let stop, lastWidth;
    const observer = new ResizeObserver(([entry]) => {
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
        {links.map(({ id, style, href, source }) => {
          if (href)
            return (
              <a
                key={id}
                style={style}
                href={href}
                aria-label={href}
                target="_blank"
                rel="noopener noreferrer"
              />
            );
          // Destinations refer to physical pages, including during an edit.
          const target = order.indexOf(source) + 1;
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
}) {
  const [size, setSize] = useState({ width: 8.5, height: 11, rotation: 0 });
  const [page, setPage] = useState(null);
  const [failed, fail] = useState(false);
  const { ratio, surface } = bounds(size, correction);

  useEffect(() => {
    if (!render || !session?.pdf || failed) {
      setPage(null);
      return;
    }
    let closed = false,
      loaded;
    session.pdf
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
  }, [render, session, source, failed]);

  return (
    <div className="pdf-page" data-page={number} data-source-page={source}>
      <div className="paper" style={{ "--ratio": ratio }}>
        {render && (failed || session?.retry) ? (
          <button
            className="pdf-retry"
            onClick={session?.retry ?? (() => fail(false))}
          >
            <RefreshCw /> Retry page {number}
          </button>
        ) : render && page ? (
          <Surface style={surface} {...{ page, session, order, jump, fail }} />
        ) : null}
      </div>
    </div>
  );
});
