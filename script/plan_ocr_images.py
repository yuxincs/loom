# /// script
# requires-python = ">=3.12,<3.14"
# dependencies = ["pypdfium2==5.15.2"]
# ///

"""Plan recovery of MiniCPM crops from the original files, without changing Loom.

Print one record per document to stdout. Legacy refresh batches joined sections
without a page break, so local page numbers can repeat. For ambiguous singleton
sections, --page-map takes a JSON object mapping the SHA-256 of the OCR text to
a verified list of one-based page numbers in image-reference order.
Use --attached for the later PNG migration to reuse the verified page numbers
and stable image IDs from an existing geometry import.
"""

import argparse
import hashlib
import json
import re
import sqlite3
from collections import defaultdict
from contextlib import closing
from pathlib import Path

import pypdfium2 as pdfium

# Version 1 of the bulk OCR refresh. Keep this historical split policy fixed.
BATCH = 20
LIMIT = 32 * 1024 * 1024
BREAK = "<!-- page-break -->"
IMAGE = re.compile(
    r"imgs/input(?:_page_([0-9]+))?/[0-9]+_img_in_"
    r"(?:image|header_image|footer_image|chart|seal)_box_"
    r"[0-9]+_[0-9]+_[0-9]+_[0-9]+\.png"
)


class Size:
    """Count PDFium output bytes without retaining a second copy of the file."""

    def __init__(self):
        self.total = 0

    def write(self, data):
        self.total += len(data)
        return len(data)


def sections(pdf, start, end):
    if end - start <= BATCH:
        size = Size()
        with pdfium.PdfDocument.new() as part:
            part.import_pages(pdf, pages=list(range(start, end)))
            part.save(size)
        if size.total <= LIMIT or end == start + 1:
            # An oversized single page went through OCR as a standalone PNG.
            yield start, end, size.total > LIMIT
            return
    mid = (start + end) // 2
    yield from sections(pdf, start, mid)
    yield from sections(pdf, mid, end)


def batches(path, count):
    with path.open("rb") as source:
        if source.read(5) != b"%PDF-":
            if count != 1:
                raise ValueError("unexpected image page count")
            return [(0, 1, True)]
    with pdfium.PdfDocument(path) as pdf:
        if len(pdf) != count:
            raise ValueError("page count differs from the OCR refresh")
        if count <= BATCH and path.stat().st_size <= LIMIT:
            return [(0, count, False)]
        return list(sections(pdf, 0, count))


def image_pages(parts, text, overrides):
    # At each part boundary the marker count is shared by the previous last
    # page and the new first page. Combine it with each image's local page.
    lookup = defaultdict(list)
    markers = 0
    for start, end, png in parts:
        for page in range(start + 1, end + 1):
            local = None if png else page - start
            lookup[markers + page - start - 1, local].append(page)
        markers += end - start - 1
    if markers != text.count(BREAK):
        raise ValueError("cannot reproduce legacy PDF section boundaries")

    refs = list(IMAGE.finditer(text))
    if len(re.findall(r"imgs/input(?:_page_|/)", text)) != len(refs):
        raise ValueError("unrecognized MiniCPM image reference")
    if overrides is not None and (
        not isinstance(overrides, list) or len(overrides) != len(refs)
    ):
        raise ValueError("invalid page map or wrong number of images")
    pages = defaultdict(list)
    markers = position = previous = 0
    for index, match in enumerate(refs):
        markers += text.count(BREAK, position, match.start())
        position = match.end()
        local = int(match[1]) if match[1] else None
        options = lookup[markers, local]
        if not options:
            raise ValueError(f"no valid page for image {index}")
        if overrides is not None:
            page = overrides[index]
        elif len(options) == 1:
            page = options[0]
        else:
            raise ValueError(f"image {index} needs a verified --page-map")
        if type(page) is not int or page not in options or page < previous:
            raise ValueError(f"invalid page for image {index}")
        pages[page].append({"index": index, "ref": match[0]})
        previous = page
    return pages


def attached_pages(db, doc, parts, text):
    # Historical imports wrote rows in Markdown order, even for identical
    # references in separate PDF sections. Never key the manifest by src.
    rows = db.execute(
        """SELECT id,src,json_extract(geometry,'$.page') FROM document_images
           WHERE document_id=? AND stage_page IS NULL ORDER BY id""",
        (doc,),
    ).fetchall()
    pages = image_pages(parts, text, [page for _, _, page in rows])
    for entries in pages.values():
        for entry in entries:
            image_id, src, _ = rows[entry["index"]]
            if image_id < 1 or entry["ref"] != src:
                raise ValueError("attached images do not match OCR")
            entry["image_id"] = image_id
    return pages


def plan(db, originals, page_map, *, attached=False):
    originals = originals.resolve(strict=True)
    imported = set()
    if db.execute(
        "SELECT 1 FROM sqlite_master WHERE type='table' AND name='document_images'"
    ).fetchone():
        imported = {
            row[0]
            for row in db.execute(
                "SELECT DISTINCT document_id FROM document_images"
                + (" WHERE stage_page IS NULL" if attached else "")
            )
        }
    elif attached:
        raise ValueError("no document_images table for --attached")
    for doc, source, text, count in db.execute(
        """SELECT d.id, d.path, d.content, r.pages
           FROM documents d JOIN ocr_refresh r ON r.document_id=d.id
           WHERE d.status='ready' AND r.state='applied'
             AND instr(d.content, 'imgs/input')>0 ORDER BY d.id"""
    ):
        if not re.search(r"imgs/input(?:_page_|/)", text):
            continue
        if attached and doc not in imported:
            continue
        if not attached and doc in imported:
            raise ValueError(f"document {doc} already has images, refusing to replan")
        digest = hashlib.sha256(text.encode("utf-8")).hexdigest()
        path = Path(source).resolve()
        if doc <= 0 or not path.is_relative_to(originals) or not path.is_file():
            raise ValueError(f"document {doc} has no valid original under --originals")
        try:
            parts = batches(path, count)
            if attached:
                pages = attached_pages(db, doc, parts, text)
            else:
                pages = image_pages(parts, text, page_map.get(digest))
        except ValueError as error:
            raise ValueError(f"document {doc}: {error}") from None
        yield {
            "id": doc,
            "path": path.relative_to(originals).as_posix(),
            "digest": digest,
            "pages": pages,
            "sections": [
                [a, b] for a, b, png in parts if not png and (a or b != count)
            ],
        }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data", type=Path, default=Path(".loom"))
    parser.add_argument("--originals", type=Path, default=Path(".eval/raw_documents"))
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--page-map", type=Path)
    mode.add_argument(
        "--attached", action="store_true", help="plan PNGs for attached geometry"
    )
    args = parser.parse_args()
    overrides = json.loads(args.page_map.read_text()) if args.page_map else {}
    uri = (args.data / "loom.sqlite").resolve().as_uri() + "?mode=ro"
    with closing(sqlite3.connect(uri, uri=True)) as db:
        db.execute("BEGIN")  # Read contents and image ownership from a single snapshot.
        try:
            records = list(plan(db, args.originals, overrides, attached=args.attached))
        except ValueError as error:
            parser.error(str(error))
    for record in records:
        print(json.dumps(record, separators=(",", ":")))


if __name__ == "__main__":
    main()
