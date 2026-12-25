# /// script
# requires-python = ">=3.12,<3.14"
# dependencies = [
#     "minicpm-ocr[all]==1.0.5",
#     "paddleocr==3.4.1",
#     "paddlepaddle==3.2.1",
#     "paddlex==3.4.2",
#     "rapidfuzz==3.14.7",
#     "numpy==2.5.5",
#     "opencv-contrib-python==4.10.0.84",
#     "Pillow==13.0.0",
#     "PyMuPDF==2.2",
#     "pypdfium2==5.15.2",
# ]
# ///

"""Recover historical MiniCPM 1.0.5 figure geometry without text recognition.

From the project root, run with uv run --script script/recover_ocr_images.py
--output .eval/<private-run> < manifest.jsonl. Reuse the output directory
only with the same manifest. Each row has id, path relative to --originals,
and pages mapping absolute 1-based page numbers to [{index, ref}, ...].
The original SDK references can be section-relative. No OCR text is needed.
Use --png to also export each SDK crop beside its JSON descriptor and include
its SHA-256 digest and byte count. Keep this private export outside the live
image store. Core imports and publishes the files separately.
"""

import argparse
import hashlib
import io
import json
import os
import re
import subprocess
import sys
import tempfile
from concurrent.futures import ProcessPoolExecutor, as_completed
from contextlib import closing
from pathlib import Path

from PIL import Image

REF = re.compile(
    r"imgs/input(?P<pdf>_page_[0-9]+)?/[0-9]+_img_in_"
    r"(?P<label>image|header_image|footer_image|chart|seal)_box_"
    r"(?P<box>[0-9]+_[0-9]+_[0-9]+_[0-9]+)\.png"
)


def init_worker():
    # Avoid SDK diagnostics exposing paths or document metadata in progress logs.
    with open(os.devnull, "w") as sink:
        os.dup2(sink.fileno(), 1)
        os.dup2(sink.fileno(), 2)
    os.environ["PADDLE_PDX_DISABLE_MODEL_SOURCE_CHECK"] = "True"
    os.environ["OMP_NUM_THREADS"] = "1"
    global detector, upright
    detector, upright = load_models()


def load_models():
    from minicpmvocr.cli import _quickstart_layout_model, _quickstart_upright_dirs
    from minicpmvocr.config import DEFAULT_CONFIG
    from minicpmvocr.layouts import create_layout_detector
    from minicpmvocr.pipeline.upright import UprightCorrector

    detector = create_layout_detector(
        {
            **DEFAULT_CONFIG["layout"],
            "model_dir": _quickstart_layout_model(),
            "device": "cpu",
        }
    )
    detector.start()
    upright = UprightCorrector(
        {"upright": {**DEFAULT_CONFIG["upright"], **_quickstart_upright_dirs()}}
    )
    return detector, upright


def geometry(image, number, detector, upright, wanted, *, crops=None):
    import cv2
    import numpy as np

    pixels, rotation = upright.correct(np.asarray(image))
    page = Image.fromarray(pixels)
    detections = detector.detect([page])[0]
    # MiniCPM rounds the original float boxes in its Markdown filenames,
    # whereas PaddleX CropByBoxes truncates coordinates for NumPy slicing.
    # Match the former, then retain the actual half-open pixel bounds.
    raw = {(d["label"], tuple(round(v) for v in d["bbox"])): d for d in detections}
    result = {}
    for block in detector.crop(page, detections):
        key = block["label"], tuple(block["bbox"])
        if key not in wanted or key not in raw or block["image"] is None:
            continue
        xmin, ymin, xmax, ymax = (int(v) for v in raw[key]["bbox"])
        x0, x1, _ = slice(xmin, xmax).indices(page.width)
        y0, y1, _ = slice(ymin, ymax).indices(page.height)
        polygon = [[int(x), int(y)] for x, y in block["polygon"]]
        # Verify that the recovered shape reproduces PaddleX's masked crop
        # exactly before trusting either the geometry or the SDK pixels.
        crop = pixels[y0:y1, x0:x1].copy()
        if polygon:
            mask = np.zeros(crop.shape[:2], dtype=np.uint8)
            cv2.fillPoly(mask, [np.array(polygon, dtype=np.int32) - (x0, y0)], 1)
            crop[mask == 0] = 255
        if not crop.size or not np.array_equal(crop, block["image"]):
            continue
        if crops is not None:
            crops[key] = block["image"]
        result[key] = {
            "page": number,
            "bbox": [x0, y0, x1, y1],
            "page_width": page.width,
            "page_height": page.height,
            "angle": rotation["correction"] if rotation.get("applied") else 0.0,
            "polygon": polygon,
        }
    return result


def render(path, signature, number, as_pdf, section):
    if signature.startswith(b"%PDF-"):
        if as_pdf:
            import pymupdf as fitz

            if section:
                # PDFium can change how transparency and annotations rasterize.
                # Replay the section that the OCR service actually received.
                import pypdfium2 as pdfium

                start, end = section
                with pdfium.PdfDocument(path) as pdf, pdfium.PdfDocument.new() as part:
                    part.import_pages(pdf, pages=list(range(start, end)))
                    buffer = io.BytesIO()
                    part.save(buffer)
                source = fitz.open(stream=buffer.getvalue(), filetype="pdf")
                number -= start
            else:
                source = fitz.open(path)
            with source as pdf:
                page = pdf[number - 1]
                pix = page.get_pixmap(matrix=fitz.Matrix(2, 2), alpha=False)
                return Image.frombytes("RGB", (pix.width, pix.height), pix.samples)
        # refresh_ocr.pdf_parts sends an oversized single page as PNG.
        import pypdfium2 as pdfium

        with pdfium.PdfDocument(path) as pdf, closing(pdf[number - 1]) as page:
            scale = min(3.0, 3000 / max(page.get_size()))
            with closing(page.render(scale=scale)) as bitmap:
                return bitmap.to_pil().convert("RGB")
    if number != 1 or as_pdf:
        raise ValueError("invalid raster page")
    if b"ftyp" in signature:
        with tempfile.TemporaryDirectory() as temp:
            png = Path(temp) / "decoded.png"
            subprocess.run(
                ["/usr/bin/sips", "-s", "format", "png", path, "--out", png], check=True
            )
            with Image.open(png) as image:
                return image.convert("RGB")
    with Image.open(path) as image:
        return image.convert("RGB")


def save_figure(output, index, figure, pixels=None):
    # Publish the descriptor last. A restart verifies both the length and
    # digest of any existing PNG before skipping the page.
    with tempfile.TemporaryDirectory(dir=output) as scratch:
        if pixels is not None:
            from minicpmvocr.backends import PNG_COMPRESS_LEVEL

            png = Path(scratch) / "crop.png"
            # Match minicpmvocr.pipeline._blocks._attach_output_images.
            Image.fromarray(pixels).save(png, compress_level=PNG_COMPRESS_LEVEL)
            with png.open("rb") as f:
                digest = hashlib.file_digest(f, "sha256").hexdigest()
            figure = {**figure, "sha256": digest, "bytes": png.stat().st_size}
            png.replace(output / f"{index}.png")
        tmp = Path(scratch) / "geometry.json"
        tmp.write_text(json.dumps(figure, allow_nan=False, separators=(",", ":")))
        tmp.replace(output / f"{index}.json")


def recover(job, png=False):
    doc, path, output, number, as_pdf, section, entries = job
    errors = []
    try:
        with path.open("rb") as f:
            signature = f.read(12)
        wanted = {(label, box) for _, label, box in entries}
        image = render(path, signature, number, as_pdf, section)
        crops = {} if png else None
        figures = geometry(image, number, detector, upright, wanted, crops=crops)
        if section and as_pdf and (missing := wanted - figures.keys()):
            # A section may include pages sent directly from the original.
            original = render(path, signature, number, as_pdf, None)
            figures.update(
                geometry(original, number, detector, upright, missing, crops=crops)
            )
        for index, label, box in entries:
            figure = figures.get((label, box))
            if figure is None:
                errors.append(
                    f"mismatch id={doc} page={number} index={index} {label} box={box}"
                )
                continue
            pixels = crops[label, box] if crops is not None else None
            save_figure(output, index, figure, pixels)
    # Isolate errors from third-party codecs without logging document details.
    except Exception as exc:  # noqa: BLE001
        errors.append(f"error id={doc} page={number} kind={type(exc).__name__}")
    return errors


def complete_png(path, figure):
    if (
        path.is_symlink()
        or not path.is_file()
        or path.stat().st_size != figure["bytes"]
    ):
        return False
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest() == figure["sha256"]


def complete(path, page, box, png=False):
    if not path.is_symlink() and path.is_file():
        try:
            figure = json.loads(path.read_text())
            x0, y0, x1, y1 = figure["bbox"]
            return (
                figure["page"] == page
                and 0 <= x0 < x1 <= figure["page_width"]
                and 0 <= y0 < y1 <= figure["page_height"]
                and all(abs(x - y) <= 1 for x, y in zip(figure["bbox"], box))
                and -360 <= figure["angle"] <= 360
                and all(type(x) is int and type(y) is int for x, y in figure["polygon"])
                and (not png or complete_png(path.with_suffix(".png"), figure))
            )
        except (KeyError, TypeError, OSError, ValueError):
            pass
    return False


def jobs(originals, output, png=False):
    seen = set()
    for line in sys.stdin:
        row = json.loads(line)
        doc = row["id"]
        relative = Path(row["path"])
        path = (originals / relative).resolve()
        if type(doc) is not int or doc < 1 or doc in seen:
            raise ValueError("invalid document id")
        if (
            relative.is_absolute()
            or not path.is_relative_to(originals)
            or not path.is_file()
        ):
            raise ValueError(f"invalid original for id={doc}")
        seen.add(doc)
        target = output / str(doc)
        if target.is_symlink():
            raise ValueError("unsafe output directory")
        target.mkdir(mode=0o700, exist_ok=True)
        indices = set()
        for page, refs in row["pages"].items():
            number = int(page)
            entries = []
            modes = set()
            for entry in refs:
                index = entry["index"]
                match = REF.fullmatch(entry["ref"])
                if (
                    not match
                    or number < 1
                    or type(index) is not int
                    or index < 0
                    or index in indices
                ):
                    raise ValueError(f"invalid figure for id={doc} page={number}")
                indices.add(index)
                modes.add(bool(match["pdf"]))
                box = tuple(map(int, match["box"].split("_")))
                if not complete(target / f"{index}.json", number, box, png):
                    entries.append((index, match["label"], box))
            if entries:
                if len(modes) != 1:
                    raise ValueError(f"inconsistent page for id={doc} page={number}")
                section = next(
                    ((a, b) for a, b in row.get("sections", []) if a < number <= b),
                    None,
                )
                yield doc, path, target, number, modes.pop(), section, entries


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--originals", type=Path, default=Path(".eval/raw_documents"))
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--workers", type=int, default=3)
    parser.add_argument(
        "--png", action="store_true", help="also export the verified SDK PNGs"
    )
    args = parser.parse_args()
    os.umask(0o077)
    originals = args.originals.resolve()
    output = args.output.resolve()
    if output.is_relative_to(originals) or originals.is_relative_to(output):
        parser.error("keep originals separate from output")
    output.mkdir(mode=0o700, parents=True, exist_ok=True)
    if output.stat().st_mode & 0o077:
        parser.error("use a private output directory")
    try:
        pending = list(jobs(originals, output, args.png))
    except (KeyError, TypeError, ValueError, OSError) as exc:
        raise SystemExit(f"Invalid recovery manifest ({type(exc).__name__})") from None
    print(
        f"pending pages={len(pending)} images={sum(len(j[-1]) for j in pending)}",
        flush=True,
    )
    failures = 0
    with ProcessPoolExecutor(max_workers=args.workers, initializer=init_worker) as pool:
        futures = [pool.submit(recover, job, args.png) for job in pending]
        for n, future in enumerate(as_completed(futures), 1):
            for failure in future.result():
                print(failure, flush=True)
                failures += 1
            if n % 25 == 0 or n == len(futures):
                print(f"pages={n}/{len(futures)} errors={failures}", flush=True)
    return int(failures > 0)


if __name__ == "__main__":
    sys.exit(main())
