"""Read and reopen synthetic PDFs in Chrome, counting requests to the viewer API."""

import re
from collections import Counter
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from pdf_fixture import check_thumbnail, serve_pdf
from playwright.sync_api import expect, sync_playwright

DIST = Path(__file__).resolve().parents[1] / "frontend/dist"
CAPACITY = 16
PADDING = 2 * 1024**2
documents = {
    n: {
        "id": n,
        "title": f"Statement {n:02d}",
        "date": f"2026-03-{31 - n:02d}",
        "mime": "application/pdf",
        "original": True,
        "pages": 48 if n == 5 else 1,
        "revision": "first",
        "detail_revision": "initial",
        "status": "ready",
        "snippet": "",
        "collection_ids": [],
    }
    for n in range(1, CAPACITY + 2)
}
details, files, thumbnails = Counter(), Counter(), Counter()
pdf_ranges = []
errors = []


def transcript(doc):
    return f"OCR {doc['id']} {doc['detail_revision']}"


def printed(doc):
    return f"Paper {doc['id']} {doc['revision']}"


def serve(route):
    req = route.request
    url = urlsplit(req.url)
    if url.netloc != "localhost" or req.method != "GET":
        errors.append((req.method, req.url))
        return route.abort()
    if url.path == "/":
        return route.fulfill(path=DIST / "index.html")
    if url.path.startswith("/assets/"):
        return route.fulfill(path=DIST / "assets" / Path(url.path).name)
    if url.path == "/api/v1/collections":
        return route.fulfill(json={"collections": []})
    if url.path == "/api/v1/documents":
        rows = list(documents.values())
        if parse_qs(url.query).get("sort") == ["oldest"]:
            rows.reverse()
        return route.fulfill(json={"total": len(rows), "documents": rows})
    match = re.fullmatch(r"/api/v1/documents/(\d+)(/file|/thumbnail)?", url.path)
    if not match:
        errors.append(req.url)
        return route.abort()
    number = int(match[1])
    doc = documents[number]
    if match[2] == "/thumbnail":
        check_thumbnail(url, doc)
        params = parse_qs(url.query)
        assert params["revision"] == [doc["revision"]], url
        width, sheet = int(params["width"][0]), int(params["page"][0])
        assert width in (212, 440) and 1 <= sheet <= doc["pages"]
        thumbnails[number, doc["revision"], width, sheet] += 1
        # Only two of these three images fit in 16 MiB. Keep the rest small
        # so scrolling the real rail can touch each large image separately.
        large = number == 5 and width == 212 and sheet in (1, 24, 48)
        marker = width + sheet + (100 if doc["revision"] == "second" else 0)
        body = f'<svg xmlns="http://www.w3.org/2000/svg" width="{marker}" height="400"/>'
        return route.fulfill(
            content_type="image/svg+xml",
            body=body.ljust(6 * 1024**2) if large else body,
        )
    if match[2] == "/file":
        files[number] += 1
        if number == 4 and files[number] == 1:
            return route.fulfill(status=503)
        if number == 5:
            labels = [printed(doc)] + [f"Sheet {i}" for i in range(2, doc["pages"] + 1)]
            return serve_pdf(route, doc, labels, padding=PADDING, ranges=pdf_ranges)
        return serve_pdf(route, doc, [printed(doc)])
    details[number] += 1
    if number == 3 and details[number] == 1:
        return route.fulfill(status=503, json={"detail": "Try again"})
    text = transcript(doc)
    ranges = [{"page": 1, "start": 0, "end": len(text)}]
    for i in range(2, doc["pages"] + 1):
        start = len(text) + 2
        text += f"\n\nSheet {i}"
        ranges.append({"page": i, "start": start, "end": len(text)})
    corrections = []
    if doc["revision"] == "second":
        corrections.append({"page": 1, "clockwise": 90, "deskew": -1.5, "confidence": 0.99})
    return route.fulfill(
        json=doc | {"content": text, "images": [], "page_ranges": ranges, "page_corrections": corrections}
    )


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(channel="chrome")
    page = browser.new_page(
        viewport={"width": 1280, "height": 1700}, service_workers="block"
    )
    # Routing disables Chrome's HTTP cache. Every hit below must be Loom's.
    page.context.route("**/*", serve)
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.clock.set_fixed_time("2026-03-01T00:00:00Z")
    page.goto("http://localhost/")
    cover = page.locator('.item[aria-posinset="1"] .preview img')
    expect(cover).to_have_js_property("naturalWidth", 441)
    page.get_by_label("List view").click()
    expect(cover).to_have_count(0)
    page.get_by_label("Grid view").click()
    expect(cover).to_have_js_property("naturalWidth", 441)
    assert thumbnails[1, "first", 440, 1] == 1
    page.get_by_label("List view").click()
    reader = page.get_by_role("dialog", name="Document reader")
    titles = page.locator(".item .document strong")

    def check_rail(sheet, requests):
        thumb = reader.locator(f'.pdf-thumb-row[data-source-page="{sheet}"] img')
        thumb.scroll_into_view_if_needed()
        expect(thumb).to_have_js_property("naturalWidth", 212 + sheet)
        assert thumbnails[5, "first", 212, sheet] == requests, thumbnails
        # Off-screen slots must release their decoded images even on a hit.
        far = 48 if sheet == 1 else 1
        expect(reader.locator(f'.pdf-thumb-row[data-source-page="{far}"] img[src]')).to_have_count(0)

    def visit(number, detail_count=1, file_count=1, retry=None):
        doc = documents[number]
        page.locator(".item .document").get_by_text(doc["title"], exact=True).click()
        if retry:
            reader.get_by_role("button", name=retry, exact=True).click()
        expect(reader.locator(".ocr-page").first).to_contain_text(transcript(doc))
        first = reader.locator('.pdf-page[data-page="1"]')
        expect(first.locator(".pdf-surface canvas")).to_be_in_viewport()
        expect(first.locator(".textLayer")).to_have_text(printed(doc))
        if number == 5:
            check_rail(1, 1)
            if file_count is not None:
                # Promote page 1, overflow with 48, then check the victim.
                check_rail(24, 1)
                check_rail(1, 1)
                check_rail(48, 1)
                check_rail(1, 1)
                check_rail(24, 2)
        if doc["revision"] == "second":
            # A warmed PDF must reopen corrected even after using the
            # original-orientation preview. Neither toggle needs a fetch.
            surface = first.locator(".pdf-surface")
            expect(surface).to_have_attribute("style", re.compile(r"rotate\(88\.5deg\)"))
            reader.get_by_role("button", name="Original orientation", exact=True).click()
            expect(surface).to_have_attribute("style", re.compile(r"rotate\(0deg\)"))
        reader.get_by_label("Close reader").click()
        expect(reader).to_be_hidden()
        assert details[number] == detail_count, (number, details[number])
        if file_count is not None:
            assert files[number] == file_count, (number, files[number])
        assert not errors, errors

    visit(1)
    visit(1)

    # Fetch new summaries without changing the title, status or page count.
    # A published transcript can change while the same PDF remains valid.
    documents[1]["detail_revision"] = "corrected"
    page.get_by_label("Sort documents").select_option("oldest")
    expect(titles.first).to_have_text(documents[CAPACITY + 1]["title"])
    visit(1, 2, 1)
    documents[1].update(revision="second", detail_revision="edited")
    page.get_by_label("Sort documents").select_option("title")
    expect(titles.first).to_have_text(documents[1]["title"])
    page.get_by_label("Grid view").click()
    expect(cover).to_have_js_property("naturalWidth", 541)
    assert thumbnails[1, "second", 440, 1] == 1
    page.get_by_label("List view").click()
    visit(1, 3, 2)

    # A failed request must leave the other half readable and reusable.
    visit(2)
    visit(3, 2, 1, retry="Retry loading text")
    visit(3, 2, 1)
    visit(4, 1, 2, retry="Retry page 1")
    visit(4, 1, 2)

    # A large stream on a distant page should stay unread. Rendering the
    # first sheet again must reuse both the opening and cross-reference ranges.
    visit(5, file_count=None)
    assert files[5] == len(pdf_ranges) >= 2, pdf_ranges
    assert pdf_ranges[0][0] == 0 and any(end >= PADDING for _, end in pdf_ranges)
    assert sum(end - start + 1 for start, end in pdf_ranges) < PADDING
    visit(5, file_count=files[5])
    for n in range(6, CAPACITY + 1):
        visit(n)

    # Promote the oldest entry, then overflow by exactly one. A FIFO cache
    # loses document 1. An unbounded cache never fetches document 2 again.
    visit(1, 3, 2)
    visit(CAPACITY + 1)
    visit(1, 3, 2)
    visit(2, 2, 2)

    page.reload()
    visit(1, 4, 3)
    # Another client published a new transcript while the tab was idle.
    # The stale list is refreshed and the file is still reusable.
    documents[1]["detail_revision"] = "external"
    page.clock.set_fixed_time("2026-03-01T00:05:01Z")
    visit(1, 5, 3)
    visit(1, 5, 3)
    browser.close()
    print("PDF ranges, OCR, covers, page thumbnails, revisions, retries, LRU eviction, reload and expiry passed")
