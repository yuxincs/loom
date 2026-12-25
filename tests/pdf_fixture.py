"""Small, self-contained PDFs for the intercepted browser tests."""

from urllib.parse import parse_qs, urlsplit

EXTERNAL = "https://example.invalid/reference"


def pdf(labels, *, mixed=False, jump=None, padding=0):
    """Helvetica and a colored marker on each page, with optional links on page 1."""
    pages = list(range(4, 4 + 2 * len(labels), 2))
    kids = " ".join(f"{n} 0 R" for n in pages)
    objects = [
        "<< /Type /Catalog /Pages 2 0 R >>",
        f"<< /Type /Pages /Count {len(pages)} /Kids [{kids}] >>",
        "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
    ]
    annotations = []
    if jump:
        actions = [f"/Dest [{pages[jump - 1]} 0 R /Fit]"]
        for uri in (
            EXTERNAL,
            "javascript:blocked",
            "data:text/plain,blocked",
            "file:///blocked",
        ):
            actions.append(f"/A << /S /URI /URI ({uri}) >>")
        for i, action in enumerate(actions):
            y = 640 - 45 * i
            annotations.append(
                f"<< /Type /Annot /Subtype /Link /Rect [120 {y} 340 {y + 30}] "
                f"/Border [0 0 0] {action} >>"
            )
    for i, (number, label) in enumerate(zip(pages, labels), 1):
        width, height = (800, 600) if mixed and i % 4 == 0 else (600, 800)
        links = ""
        if i == 1 and annotations:
            refs = " ".join(f"{pages[-1] + 2 + n} 0 R" for n in range(len(annotations)))
            links = f"/Annots [{refs}]"
        objects.append(
            f"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 {width} {height}] "
            f"/Resources << /Font << /F1 3 0 R >> >> /Contents {number + 1} 0 R {links} >>"
        )
        text = label.replace("\\", "\\\\").replace("(", "\\(").replace(")", "\\)")
        stream = (
            f"q 0.1 0.6 0.4 rg 30 {height - 90} 60 60 re f Q\n"
            f"BT /F1 24 Tf 120 {height - 70} Td ({text}) Tj ET\n"
        )
        # A length-delimited stream on a distant page exercises range reads.
        # Bare whitespace between PDF objects still needs to be tokenized.
        if padding and i == len(labels) // 3:
            stream += "% " + "x" * padding + "\n"
        objects.append(f"<< /Length {len(stream)} >>\nstream\n{stream}endstream")
    objects.extend(annotations)

    output = bytearray(b"%PDF-1.4\n")
    offsets = []
    for number, obj in enumerate(objects, 1):
        offsets.append(len(output))
        output.extend(f"{number} 0 obj\n{obj}\nendobj\n".encode("ascii"))
    start = len(output)
    size = len(objects) + 1
    output.extend(f"xref\n0 {size}\n0000000000 65535 f \n".encode())
    for offset in offsets:
        output.extend(f"{offset:010d} 00000 n \n".encode())
    output.extend(
        f"trailer\n<< /Size {size} /Root 1 0 R >>\nstartxref\n{start}\n%%EOF\n".encode()
    )
    return bytes(output)


def serve_pdf(route, doc, labels=None, *, ranges=None, **options):
    url = urlsplit(route.request.url)
    assert route.request.method == "GET"
    assert url.path == f"/api/v1/documents/{doc['id']}/file"
    assert parse_qs(url.query) == {"revision": [doc["revision"]]}, url
    labels = labels or [f"Selectable sheet {n}" for n in range(1, doc["pages"] + 1)]
    assert len(labels) == doc["pages"]
    body = pdf(labels, **options)
    headers = {"Accept-Ranges": "bytes"}
    status = 200
    request = route.request.headers.get("range")
    if request:
        assert request.startswith("bytes=")
        start, end = map(int, request[6:].split("-"))
        end = min(end, len(body) - 1)
        assert 0 <= start <= end
        headers["Content-Range"] = f"bytes {start}-{end}/{len(body)}"
        body = body[start : end + 1]
        status = 206
        if ranges is not None:
            ranges.append((start, end))
    route.fulfill(
        status=status, headers=headers, content_type="application/pdf", body=body
    )


def check_thumbnail(url, doc):
    assert url.path == f"/api/v1/documents/{doc['id']}/thumbnail"
    # Small thumbnails still belong in the library and page rail. The PDF
    # reader must render the original locally, even when zoomed in.
    if doc["mime"] == "application/pdf":
        assert int(parse_qs(url.query).get("width", ["320"])[0]) <= 512, url
