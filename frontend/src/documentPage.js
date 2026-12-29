import { useQueries } from "@tanstack/react-query";
import { listDocuments, searchDocuments } from "../../api/generated/core.js";

export function fetchDocumentPage({ q = "", semantic, ...filters }, options) {
  const query = q.trim();
  return query
    ? searchDocuments({ ...filters, q: query, semantic }, options)
    : listDocuments(filters, options);
}

// Both virtual lists keep batch zero subscribed for the count. A scrollbar
// jump can load the visible range directly, skipping intervening batches.
export function useDocumentPages({
  first,
  visible,
  batchSize,
  query,
  columns = 1,
  preload = 0,
}) {
  const start = ((visible[0]?.index ?? 0) - preload) * columns;
  const end = ((visible.at(-1)?.index ?? 0) + 1 + preload) * columns;
  const from = Math.max(1, Math.floor(start / batchSize));
  const limit = Math.min(end, first?.total ?? 0);
  const queries = [];
  for (let i = from; i * batchSize < limit; i++) queries.push(query(i));
  const extra = useQueries({ queries });

  function documentAt(index) {
    const batch = Math.floor(index / batchSize);
    const page = batch === 0 ? first : extra[batch - from]?.data;
    return page?.documents[index % batchSize];
  }

  return {
    documentAt,
    failed: extra.find((result) => result.isError && !result.data),
  };
}
