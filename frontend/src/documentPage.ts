import {
  useQueries,
  type QueryFilters,
  type UseQueryOptions,
} from "@tanstack/react-query";
import type { VirtualItem } from "@tanstack/react-virtual";
import {
  listDocuments,
  searchDocuments,
  type Document as LoomDocument,
  type DocumentPage,
  type DocumentSearch,
  type RequestOptions,
} from "../../api/generated/core.ts";

export function fetchDocumentPage(
  { q = "", semantic, ...filters }: Partial<DocumentSearch>,
  options?: RequestOptions
) {
  const query = q.trim();
  return query
    ? searchDocuments({ ...filters, q: query, semantic }, options)
    : listDocuments(filters, options);
}

// Both the library and the merge picker cache pages under this prefix.
// Query filters can inspect any cached value, including an unfetched page.
export function pagesContaining(
  matches: (row: LoomDocument) => boolean
): QueryFilters {
  return {
    queryKey: ["documents"],
    predicate: ({ state: { data } }) =>
      typeof data === "object" &&
      data !== null &&
      "documents" in data &&
      Array.isArray(data.documents) &&
      data.documents.some(matches),
  };
}

type PageWindow = {
  first: DocumentPage | undefined;
  visible: VirtualItem[];
  batchSize: number;
  query: (index: number) => UseQueryOptions<DocumentPage>;
  columns?: number;
  preload?: number;
};

// Both virtual lists keep batch zero subscribed for the count. A scrollbar
// jump can load the visible range directly, skipping intervening batches.
export function useDocumentPages({
  first,
  visible,
  batchSize,
  query,
  columns = 1,
  preload = 0,
}: PageWindow) {
  const start = ((visible[0]?.index ?? 0) - preload) * columns;
  const end = ((visible.at(-1)?.index ?? 0) + 1 + preload) * columns;
  const from = Math.max(1, Math.floor(start / batchSize));
  const limit = Math.min(end, first?.total ?? 0);
  const queries = [];
  for (let i = from; i * batchSize < limit; i++) queries.push(query(i));
  const extra = useQueries({ queries });

  function documentAt(index: number) {
    const batch = Math.floor(index / batchSize);
    const page = batch === 0 ? first : extra[batch - from]?.data;
    return page?.documents[index % batchSize];
  }

  return {
    documentAt,
    failed: extra.find((result) => result.isError && !result.data),
  };
}
