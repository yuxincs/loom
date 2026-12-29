import { decodeString } from "micromark-util-decode-string";
import type {
  Document as LoomDocument,
  DocumentDetail,
} from "../../api/generated/core.ts";

// The indexed title may precede the OCR text in the first chunk. Keep it
// out of the preview, since the result already shows it as a heading.
export function previewText({ snippet, snippet_range: range }: LoomDocument) {
  const text = range
    ? Array.from(snippet)
        .slice(range.start - range.end)
        .join("")
    : snippet;
  // Snippets can begin or end mid-block. Clean up common formatting while
  // keeping the preview plain text, with no links or embedded images.
  return decodeString(
    text
      .replace(/<!-- page-break -->/g, " ")
      .replace(/!\[image\]\([^)]*(?:\)|$)/gi, " ")
      .replace(/\[([^\]\n]+)\]\([^)]+\)/g, "$1")
      .replace(/^\s*#{1,6}\s+/gm, "")
      .replace(/(\*\*|__|~~)(.+?)\1/g, "$2")
      .replace(/<\/?(?:table|thead|tbody|tr|td|th|br)\b[^>]*>/gi, " ")
  ).trim();
}

// Core counts Unicode scalars. Walk forward once to map ordered source
// ranges to UTF-16 offsets without allocating an array of characters.
export function textOffsets(text: string) {
  let index = 0;
  let offset = 0;
  return (target: number) => {
    while (offset < target) {
      const point = text.codePointAt(index);
      if (point == null) return null;
      index += point > 0xffff ? 2 : 1;
      offset++;
    }
    return offset === target ? index : null;
  };
}

// The shared document cache is independent of a query. Only the search
// summary knows which section of this exact transcript supplied its preview.
export function locatePassage(
  summary: LoomDocument,
  detail: DocumentDetail | undefined
) {
  const range = summary.snippet_range;
  if (
    !range ||
    !detail?.content ||
    summary.id !== detail.id ||
    !summary.detail_revision ||
    summary.detail_revision !== detail.detail_revision ||
    !Number.isSafeInteger(range.start) ||
    !Number.isSafeInteger(range.end) ||
    range.start < 0 ||
    range.end <= range.start
  )
    return null;

  const advance = textOffsets(detail.content);
  const start = advance(range.start);
  const end = advance(range.end);
  if (start == null || end == null) return null;
  const match = detail.content.slice(start, end);
  if (!match.trim() || !summary.snippet?.endsWith(match)) return null;
  return { start, end };
}

export function queryPattern(q: string) {
  const words = q.trim().split(/\s+/).filter(Boolean);
  if (!words.length) return null;
  const terms = [...new Set(words)]
    .sort((a, b) => b.length - a.length)
    .map((term) => term.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
  return new RegExp("(" + terms.join("|") + ")", "giu");
}

// Scroll the reader once after the dialog and its lazy Markdown are visible.
// The PDF uses the same scroll container and follows the matching OCR page.
export function revealPassage(dialog: HTMLDialogElement | null) {
  if (!dialog) return;
  let frame: number | undefined;
  const find = () => {
    const anchor =
      dialog.querySelector(".ocr-markdown .search-passage mark") ??
      dialog.querySelector(".ocr-markdown .search-passage");
    if (!anchor) return;
    observer.disconnect();
    frame = requestAnimationFrame(() => {
      const pane = anchor.closest(".canvas");
      if (!pane?.clientHeight) return;
      const target = anchor.getBoundingClientRect();
      const view = pane.getBoundingClientRect();
      pane.scrollTop += target.top - view.top - pane.clientHeight * 0.3;
      const table = anchor.closest(".ocr-table, pre");
      if (table && table.scrollWidth > table.clientWidth) {
        const box = table.getBoundingClientRect();
        if (target.left < box.left || target.right > box.right)
          table.scrollLeft += target.left - box.left - 16;
      }
    });
  };
  const observer = new MutationObserver(find);
  observer.observe(dialog, { childList: true, subtree: true });
  find();
  return () => {
    observer.disconnect();
    if (frame !== undefined) cancelAnimationFrame(frame);
  };
}
