import { lazy, memo, Suspense } from "react";
import type {
  DocumentDetail,
  DocumentImage,
  SnippetRange,
} from "../../api/generated/core.ts";
import { textOffsets } from "./searchPassage";

const OcrMarkdown = lazy(() => import("./OcrMarkdown"));

type OcrPage = {
  page: number;
  from?: number;
  content?: string;
  images?: DocumentImage[];
};

export function splitOcrPages(doc: DocumentDetail): OcrPage[] | null {
  const { content, page_ranges: ranges, images = [], pages } = doc;
  const count = pages ?? ranges?.length;
  if (
    !count ||
    typeof content !== "string" ||
    (ranges?.length && ranges.length !== count)
  )
    return null;

  const crops = new Map<number, DocumentImage[]>();
  for (const image of images) {
    const { page } = image;
    if (page == null || !Number.isInteger(page) || page < 1 || page > count)
      return null;
    const group = crops.get(page);
    if (group) group.push(image);
    else crops.set(page, [image]);
  }

  if (!ranges?.length) {
    // Page count is known at upload. Keep the same paired layout while
    // reading the original and when the transcript arrives.
    if (
      !content &&
      doc.status === "processing" &&
      doc.processing_stage !== "indexing"
    ) {
      return Array.from({ length: count }, (_, index) => ({ page: index + 1 }));
    }
    // Older MiniCPM output omitted the marker between OCR batches. Only pair
    // pages when every break is accounted for, including empty first/last pages.
    if (count < 2) return null;
    const breaks = [...content.matchAll(/^<!-- page-break -->[ \t]*\r?$/gm)];
    if (breaks.length + 1 !== count) return null;
    let from = 0;
    return Array.from({ length: count }, (_, index) => {
      const stop = breaks[index];
      const text = content.slice(from, stop?.index);
      const part = {
        page: index + 1,
        from,
        content: text.trim() ? text : "",
        images: crops.get(index + 1) ?? [],
      };
      if (stop) from = stop.index + stop[0].length;
      return part;
    });
  }

  const advance = textOffsets(content);
  const result: OcrPage[] = [];
  let previous = 0;
  for (const { page, start, end } of ranges) {
    // Fall back to the complete transcript if a boundary is inconsistent.
    if (page !== result.length + 1) return null;
    const from = advance(start);
    const to = advance(end);
    if (from == null || to == null || content.slice(previous, from).trim())
      return null;
    previous = to;
    result.push({
      page,
      from,
      content: content.slice(from, to),
      images: crops.get(page) ?? [],
    });
  }
  return content.slice(previous).trim() ? null : result;
}

type OcrPagesProps = {
  data: DocumentDetail | undefined;
  pages: OcrPage[] | null;
  q: string;
  passage: SnippetRange | null;
  error: Error | null;
  refetch: () => void;
};

export default memo(function OcrPages({
  data,
  pages,
  q,
  passage,
  error,
  refetch,
}: OcrPagesProps) {
  const numbered = (pages?.length ?? 0) > 1;
  const entries: Partial<OcrPage>[] = pages ?? [data ?? {}];
  return entries.map((part, index) => (
    <article
      key={index}
      className="ocr-page"
      data-page={part.page}
      aria-label={numbered ? `OCR page ${part.page}` : undefined}
    >
      {error && !data ? (
        <button onClick={() => refetch()}>Retry loading text</button>
      ) : !data ? (
        "Loading…"
      ) : part.content ? (
        <Suspense fallback="Loading text…">
          <OcrMarkdown
            documentId={data.id}
            images={part.images}
            text={part.content}
            from={part.from ?? 0}
            passage={passage}
            q={q}
          />
        </Suspense>
      ) : data.status === "processing" &&
        data.processing_stage !== "indexing" ? (
        <div className="ocr-pending">
          <span className="ocr-placeholder">Extracting document text…</span>
          <div aria-hidden="true" className="text-lines">
            <i />
            <i />
            <i />
            <i />
          </div>
        </div>
      ) : (
        <span className="ocr-placeholder">
          {data.status === "failed"
            ? "Text extraction failed. The original is still available."
            : numbered
              ? "No text on this page."
              : "No OCR text available."}
        </span>
      )}
    </article>
  ));
});
