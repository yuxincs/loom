import { listDocuments, searchDocuments } from "../../api/generated/core.js";

export function fetchDocumentPage({ q = "", semantic, ...filters }, options) {
  const query = q.trim();
  return query
    ? searchDocuments({ ...filters, q: query, semantic }, options)
    : listDocuments(filters, options);
}
