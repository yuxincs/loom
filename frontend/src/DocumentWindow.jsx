import React, { useLayoutEffect, useRef, useState } from "react";
import { useQueries, useQuery } from "@tanstack/react-query";
import { useWindowVirtualizer } from "@tanstack/react-virtual";
import { fetchDocumentPage } from "./documentPage.js";
import { activity } from "./processing.js";
import { checkSummaries } from "./readerCache.js";

// API batches are independent of viewport size. A scrollbar jump can load
// the destination directly, without fetching every intervening result.
const batchSize = 80;

function batchOptions(params, batch) {
  const offset = batch * batchSize;
  return {
    queryKey: ["documents", params, offset],
    queryFn: async ({ client, signal }) => {
      const page = await fetchDocumentPage(
        { ...params, offset, limit: batchSize },
        { signal }
      );
      // A fresh window can land just after the reader opened from cache.
      // Revalidate that reader without interrupting a live request or draft.
      if (!signal.aborted)
        checkSummaries(page.documents, (id) =>
          client.invalidateQueries(
            { queryKey: ["document", id], type: "active" },
            { cancelRefetch: false }
          )
        );
      return page;
    },
    staleTime: 60_000,
    gcTime: 90_000,
    refetchInterval: ({ state }) =>
      state.data?.documents.some(activity) ? 3000 : false,
  };
}

// A successful POST already contains a readable document. Show it in the
// newest-first library immediately while the server refreshes the ordering,
// counts, and any filtered lists. Never insert a guess into search results.
export function showUpload(client, doc) {
  // Reused files may be outside the first window, even if we cannot see
  // their IDs in the cached rows. They never change the order or total.
  if (doc.upload_duplicate) return;
  const options = batchOptions({ q: "", sort: "recent", semantic: false }, 0);
  client.setQueryData(options.queryKey, (first) => {
    if (!first || first.documents.some((d) => d.id === doc.id)) return first;
    const {
      content,
      page_ranges,
      page_corrections,
      images,
      duplicate_matches,
      ...summary
    } = doc;
    return {
      ...first,
      total: first.total + 1,
      documents: [summary, ...first.documents].slice(0, batchSize),
    };
  });
}

export function useDocuments(params) {
  return useQuery(batchOptions(params, 0));
}

// Reuse the library's status updates. When the user changes views, check
// the remaining uploads in batches without downloading entire transcripts.
export function useUploadStatus(first, pending) {
  const summaries = new Map();
  if (pending.size && first) {
    for (const doc of first.documents) {
      // The first query can still contain the pre-edit revision. It
      // cannot confirm that work on the new revision has finished.
      const item = pending.get(doc.id);
      if (item && item.revision === doc.revision) summaries.set(doc.id, doc);
    }
  }
  const missing = [...pending.keys()].filter((id) => !summaries.has(id));
  const batches = [];
  for (let i = 0; i < missing.length; i += batchSize)
    batches.push(missing.slice(i, i + batchSize));
  const results = useQueries({
    queries: batches.map((ids) => ({
      ...batchOptions({ ids: ids.join(",") }, 0),
      gcTime: 0,
      refetchInterval: 3000,
    })),
  });
  results.forEach(({ data }, i) => {
    if (!data) return;
    // Missing IDs in a successful, unfiltered response were deleted.
    for (const id of batches[i]) summaries.set(id, null);
    for (const doc of data.documents) summaries.set(doc.id, doc);
  });
  return summaries;
}

function useRows(root, mode, count, hasSnippet) {
  const [layout, setLayout] = useState({
    columns: 1,
    margin: 0,
    gap: 0,
    height: 0,
    toolbar: 0,
  });
  const anchor = useRef(null);
  const { columns, margin, gap, height, toolbar } = layout;
  const rows = useWindowVirtualizer({
    count: height ? Math.ceil(count / columns) : 0,
    estimateSize: () => height,
    overscan: mode === "grid" ? 2 : 5,
    scrollMargin: margin,
    scrollPaddingStart: toolbar,
    gap,
  });

  useLayoutEffect(() => {
    const node = root.current;
    const bar = document.querySelector("header.top");
    function measure() {
      const style = getComputedStyle(node);
      const tracks = style.gridTemplateColumns.split(" ");
      const grid = mode === "grid";
      const image = grid
        ? (parseFloat(tracks[0]) - 2) /
          parseFloat(style.getPropertyValue("--preview-ratio"))
        : 0;
      const next = {
        columns: grid ? tracks.length : 1,
        gap: grid ? parseFloat(style.rowGap) : 0,
        height: Math.ceil(image) + (grid ? 100 : 80) + (hasSnippet ? 50 : 0),
        margin: Math.round(node.getBoundingClientRect().top + window.scrollY),
        toolbar: bar.offsetHeight,
      };
      if (Object.keys(next).every((key) => layout[key] === next[key])) return;
      if (height && window.scrollY + toolbar > margin) {
        const current = rows.getVirtualItemForOffset(window.scrollY + toolbar);
        if (current) anchor.current = current.index * columns;
      }
      setLayout(next);
    }
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(node);
    observer.observe(bar);
    window.addEventListener("resize", measure);
    return () => {
      observer.disconnect();
      window.removeEventListener("resize", measure);
    };
  }, [root, mode, hasSnippet, layout, rows, columns, height, margin, toolbar]);

  useLayoutEffect(() => {
    rows.measure();
    if (anchor.current != null) {
      rows.scrollToIndex(Math.floor(anchor.current / columns), {
        align: "start",
      });
      anchor.current = null;
    }
  }, [rows, layout, columns]);

  return { rows, ...layout };
}

export default function DocumentWindow({ first, params, mode, children }) {
  const root = useRef(null);
  const { rows, columns, height, margin, toolbar } = useRows(
    root,
    mode,
    first.total,
    Boolean(params.q)
  );
  const visible = rows.getVirtualItems();
  const start = (visible[0]?.index ?? 0) * columns;
  const end = ((visible.at(-1)?.index ?? 0) + 1) * columns;
  const batches = [];
  // Load a little ahead of the mounted rows. The parent keeps batch zero
  // subscribed for the result count.
  for (
    let i = Math.max(1, Math.floor((start - 2 * columns) / batchSize));
    i * batchSize < Math.min(first.total, end + 2 * columns);
    i++
  ) {
    batches.push(i);
  }
  const results = useQueries({
    queries: batches.map((i) => batchOptions(params, i)),
  });
  const pages = new Map([[0, first]]);
  results.forEach((result, i) => pages.set(batches[i], result.data));
  const failed = results.find((result) => result.isError && !result.data);

  return (
    <div
      ref={root}
      className={`document-window ${mode}`}
      role="list"
      aria-label="Documents"
      style={{ height: rows.getTotalSize(), "--columns": columns }}
    >
      {failed && (
        <div className="range-error" role="alert" style={{ top: toolbar + 8 }}>
          Couldn’t load documents.
          <button onClick={() => failed.refetch()}>Try again</button>
        </div>
      )}
      {visible.map((row) => {
        const begin = row.index * columns;
        const length = Math.min(columns, first.total - begin);
        return (
          <div
            key={row.key}
            ref={rows.measureElement}
            data-index={row.index}
            className="document-row"
            role="presentation"
            style={{
              transform: `translateY(${row.start - margin}px)`,
              minHeight: height,
            }}
          >
            {Array.from({ length }, (_, column) => {
              const index = begin + column;
              const document = pages.get(Math.floor(index / batchSize))
                ?.documents[index % batchSize];
              return document ? (
                <div
                  key={document.id}
                  data-id={document.id}
                  className="item"
                  role="listitem"
                  aria-posinset={index + 1}
                  aria-setsize={first.total}
                >
                  {children(document)}
                </div>
              ) : (
                <div
                  key={`loading-${index}`}
                  className="loading-slot"
                  aria-hidden="true"
                />
              );
            })}
          </div>
        );
      })}
    </div>
  );
}
