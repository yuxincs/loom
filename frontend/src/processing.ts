import type { Document as LoomDocument } from "../../api/generated/core.ts";

// Core can serve the original before OCR, and the text before the last
// passage has an embedding. Older servers expose only the ingestion status.
export function activity(doc: LoomDocument | null | undefined) {
  if (!doc || doc.status === "failed") return null;
  switch (doc.processing_stage) {
    case "ocr":
      return "Running OCR";
    case "indexing":
      return "Indexing for search";
    case "matching":
      return "Matching collections";
    default:
      return doc.status === "processing" ? "Processing" : null;
  }
}
