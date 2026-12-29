import { memo, useState, type ComponentProps } from "react";
import Markdown, { type Components, type UrlTransform } from "react-markdown";
import type { ElementContent, Parents, Root, RootContent, Text } from "hast";
import type { Root as MarkdownRoot } from "mdast";
import type { Processor } from "unified";
import type { VFile } from "vfile";
import { decodeString } from "micromark-util-decode-string";
import { queryPattern } from "./searchPassage";
import remarkGfm from "remark-gfm";
import rehypeRaw from "rehype-raw";
import rehypeSanitize, { type Options as Schema } from "rehype-sanitize";
import {
  getDocumentImageUrl,
  type DocumentImage,
  type SnippetRange,
} from "../../api/generated/core.ts";
import "./OcrMarkdown.css";

declare module "vfile" {
  interface DataMap {
    repair: { at: number; length: number };
  }
}

const cell: NonNullable<Schema["attributes"]>[string] = [
  ["align", "left", "center", "right"],
  ["colSpan", /^[1-9]\d{0,2}$/],
  ["rowSpan", /^[1-9]\d{0,3}$/],
];

// Keep table layout, text and image keys. Only the resolver below can set
// an image URL. Link labels survive as plain text.
const schema: Schema = {
  tagNames: [
    "h1",
    "h2",
    "h3",
    "h4",
    "h5",
    "h6",
    "p",
    "br",
    "hr",
    "blockquote",
    "strong",
    "b",
    "i",
    "em",
    "del",
    "s",
    "ins",
    "sub",
    "sup",
    "kbd",
    "code",
    "pre",
    "ol",
    "ul",
    "li",
    "dl",
    "dt",
    "dd",
    "div",
    "img",
    "input",
    "table",
    "caption",
    "thead",
    "tbody",
    "tfoot",
    "tr",
    "th",
    "td",
  ],
  attributes: {
    ol: ["start"],
    th: cell,
    td: cell,
    img: ["alt", "src"],
    input: [["type", "checkbox"], "checked", "disabled"],
  },
  protocols: { src: ["data"] },
  required: {},
  strip: [
    "script",
    "style",
    "iframe",
    "object",
    "template",
    "svg",
    "math",
    "title",
    "form",
    "button",
    "textarea",
    "select",
    "noscript",
  ],
};

// A truncated OCR code block can swallow all remaining figures. Only repair
// an unclosed final fence and only at a standalone, owned MiniCPM image.
function recoverFigures(this: Processor, images: DocumentImage[]) {
  return (tree: MarkdownRoot, file: VFile) => {
    const last = tree.children.at(-1);
    if (!images.length || last?.type !== "code") return;
    const text = String(file);
    const start = last.position?.start.offset;
    const stop = last.position?.end.offset;
    if (start == null || stop == null) return;
    const block = text.slice(start, stop);
    const fence = /^ {0,3}(\x60{3,}|~{3,})/.exec(block)?.[1];
    if (!fence) return;
    const end = block.slice(block.lastIndexOf("\n") + 1).trim();
    if (end.startsWith(fence) && /^(\x60+|~+)$/.test(end)) return;
    const figures = /^ {0,3}!\[image\]\((imgs\/[^\s)]+)\)[ \t]*\r?$/gim;
    for (const match of block.matchAll(figures)) {
      if (images.some((image) => image.src === match[1])) {
        const at = start + match.index;
        const close = fence + "\n\n";
        file.data.repair = { at, length: close.length };
        file.value = text.slice(0, at) + close + text.slice(at);
        return this.parse(file.value);
      }
    }
    return;
  };
}

// Each OCR section starts numbering its images again. Resolve matching
// occurrences in Markdown order, including <img> elements in HTML tables.
function imageResolver(
  documentId: number,
  images: DocumentImage[]
): UrlTransform {
  const sources = new Map<string, DocumentImage[]>();
  for (const image of images) {
    const group = sources.get(image.src);
    if (group) group.push(image);
    else sources.set(image.src, [image]);
  }
  return (url, key, node) => {
    if (node.tagName !== "img" || key !== "src") return "";
    const matches = sources.get(url);
    if (matches?.[0]) {
      const image = matches[0];
      if (matches.length > 1) matches.shift();
      // Reserve space before lazy loading to keep the reading position stable.
      node.properties.width = image.width;
      node.properties.height = image.height;
      return getDocumentImageUrl({ id: documentId, imageId: image.id });
    }
    // Embedded raster images cannot contact a remote host. Never pass through
    // arbitrary relative URLs, even those that point at another Loom document.
    return url.length <= 12 * 1024 * 1024 &&
      /^data:image\/(?:png|jpeg|gif|webp);base64,[a-z0-9+/]+={0,2}$/i.test(url)
      ? url
      : "";
  };
}

function Figure({ src, alt, width, height }: ComponentProps<"img">) {
  const [failed, setFailed] = useState<typeof src>();
  if (!src || failed === src) {
    if (alt && !/^image$/i.test(alt)) return alt;
    return src || alt ? "Image unavailable." : null;
  }
  return (
    <img
      src={src}
      alt={alt || ""}
      width={width}
      height={height}
      loading="lazy"
      decoding="async"
      onError={() => setFailed(src)}
    />
  );
}

const components: Components = {
  img: Figure,
  input: ({ type, disabled, checked }) =>
    type === "checkbox" && disabled ? (checked ? "☑" : "☐") : null,
  table: ({ children }) => (
    <div className="ocr-table">
      <table>{children}</table>
    </div>
  ),
};

// Markdown syntax can occupy source positions without appearing in the
// rendered text. Intersect each sanitized text node with the selected range.
function visibleRange(
  node: Text,
  parent: Parents,
  source: string,
  passage: SnippetRange | null,
  from: number
) {
  const code = parent.type === "element" && parent.tagName === "code";
  const position = node.position ?? (code ? parent.position : undefined);
  const left = position?.start.offset;
  const right = position?.end.offset;
  if (!passage || left == null || right == null || !node.value.trim())
    return null;
  if (passage.end <= from + left || passage.start >= from + right) return null;
  const raw = source.slice(left, right);
  const at = raw.indexOf(node.value);
  const visibleOffset = (target: number) => {
    const local = target - from - left;
    if (local <= 0) return 0;
    if (target >= from + right) return node.value.length;
    // Plain text, inline code, and text nested in a fenced code block.
    if (at >= 0) return Math.max(0, Math.min(node.value.length, local - at));
    // Account for escaped punctuation and decoded entities, e.g. &amp;.
    const prefix = raw.slice(0, local).replace(/\r\n?/g, "\n");
    return Math.min(node.value.length, decodeString(prefix).length);
  };
  const start = visibleOffset(passage.start);
  const end = visibleOffset(passage.end);
  return start < end ? { start, end } : null;
}

function highlight(query: string, passage: SnippetRange | null, from: number) {
  const pattern = queryPattern(query);
  if (!pattern && !passage) return;
  function words(text: string): ElementContent[] {
    return (pattern ? text.split(pattern) : [text]).map((value, i) => {
      const node: Text = { type: "text", value };
      return i % 2
        ? { type: "element", tagName: "mark", properties: {}, children: [node] }
        : node;
    });
  }
  // The query and OCR never become HTML. Only create our own elements
  // after sanitization, preserving headings, links, lists and table cells.
  return (tree: Root, file: VFile) => {
    const source = String(file);
    // Recovering a broken code fence can move subsequent Markdown nodes.
    // Translate the anchor into the repaired source's coordinates.
    let selected = passage;
    const repair = file.data.repair;
    if (repair && passage) {
      const at = from + repair.at;
      selected = {
        start: passage.start + (passage.start >= at ? repair.length : 0),
        end: passage.end + (passage.end > at ? repair.length : 0),
      };
    }
    function walk(parent: Parents) {
      parent.children = parent.children.flatMap<RootContent>((child) => {
        if (child.type !== "text") {
          if (child.type === "element") walk(child);
          return child;
        }
        const range = visibleRange(child, parent, source, selected, from);
        const value = child.value;
        if (!range) return words(value);
        return [
          ...words(value.slice(0, range.start)),
          {
            type: "element",
            tagName: "span",
            properties: { className: ["search-passage"], role: "mark" },
            children: words(value.slice(range.start, range.end)),
          },
          ...words(value.slice(range.end)),
        ];
      });
    }
    walk(tree);
  };
}

// Some older scans have only generic placeholders and no surviving crops.
const onlyImages = /^(?:!\[(?:image)?\]\([^\n)]*\)\s*)+$/i;

type OcrMarkdownProps = {
  text: string;
  q: string;
  passage: SnippetRange | null;
  from: number;
  documentId: number;
  images?: DocumentImage[];
};

export default memo(function OcrMarkdown({
  text,
  q,
  passage,
  from,
  documentId,
  images = [],
}: OcrMarkdownProps) {
  if (
    !images.length &&
    !/data:image\//i.test(text) &&
    onlyImages.test(text.trim())
  ) {
    return <div className="ocr-markdown">No OCR text available.</div>;
  }
  return (
    <div className="ocr-markdown">
      <Markdown
        remarkPlugins={[remarkGfm, [recoverFigures, images]]}
        rehypePlugins={[
          rehypeRaw,
          [rehypeSanitize, schema],
          [highlight, q, passage, from],
        ]}
        urlTransform={imageResolver(documentId, images)}
        components={components}
      >
        {text}
      </Markdown>
    </div>
  );
});
