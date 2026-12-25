"""Reprocess a readable document, retry a failed replacement and publish in place."""

from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from pdf_fixture import check_thumbnail, serve_pdf
from playwright.sync_api import expect, sync_playwright

DIST = Path(__file__).resolve().parents[1] / "frontend/dist"
PATH = "/api/v1/documents/7"
doc = {
    "id": 7,
    "revision": "before",
    "title": "My custom title",
    "mime": "application/pdf",
    "original": True,
    "status": "ready",
    "pages": 1,
    "date": "2026-03-01",
    "snippet": "",
    "collection_ids": [],
}
attempts, errors = [], []


def detail():
    updated = doc["revision"] == "after"
    text = "Total 18.95" if updated else "Total 18.9S"
    return doc | {
        "content": text,
        "page_ranges": [{"page": 1, "start": 0, "end": len(text)}],
        "page_corrections": [
            {"page": 1, "clockwise": 90, "confidence": 0.98, "deskew": 0}
        ]
        if updated
        else [],
        "images": [],
    }


def serve(route):
    req = route.request
    url = urlsplit(req.url)
    if url.netloc != "localhost":
        errors.append(req.url)
        return route.abort()
    if url.path == PATH + "/reprocess" and req.method == "POST":
        assert parse_qs(url.query) == {"revision": [doc["revision"]]}
        attempts.append(doc["revision"])
        doc.pop("reprocess_failed", None)
        doc["processing_stage"] = "ocr"
        return route.fulfill(status=202, json=detail())
    if req.method != "GET":
        errors.append((req.method, req.url))
        return route.abort()
    if url.path == "/":
        return route.fulfill(path=DIST / "index.html")
    if url.path.startswith("/assets/"):
        return route.fulfill(path=DIST / "assets" / Path(url.path).name)
    if url.path == "/api/v1/collections":
        return route.fulfill(json={"collections": []})
    if url.path == "/api/v1/documents":
        return route.fulfill(json={"total": 1, "documents": [doc]})
    if url.path == PATH:
        return route.fulfill(json=detail())
    if url.path == PATH + "/file":
        return serve_pdf(route, doc, ["Woodland Cinema"])
    if url.path == PATH + "/thumbnail":
        check_thumbnail(url, doc)
        return route.fulfill(
            content_type="image/svg+xml",
            body='<svg xmlns="http://www.w3.org/2000/svg" width="300" height="400"/>',
        )
    errors.append(req.url)
    return route.abort()


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(channel="chrome")
    page = browser.new_page(
        viewport={"width": 1280, "height": 900}, service_workers="block"
    )
    page.context.route("**/*", serve)
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.goto("http://localhost/")
    card = page.locator(".item .document")
    card.click()
    reader = page.get_by_role("dialog", name="Document reader")
    action = reader.get_by_role("button", name="Reprocess", exact=True)
    failure = reader.get_by_text("Reprocessing failed", exact=True)
    expect(action).to_have_attribute(
        "title", "Reprocess document and replace its title"
    )

    def readable(title, text, revision):
        expect(reader.locator(".title h2")).to_have_text(title, timeout=10000)
        expect(reader.locator(".ocr-page")).to_contain_text(text)
        expect(reader.locator(".pdf-surface canvas")).to_be_in_viewport()
        expect(reader.locator(".textLayer")).to_have_text("Woodland Cinema")
        base = f"{PATH}/file?revision={revision}"
        modified = reader.get_by_label("Download modified")
        if revision == "after":
            expect(modified).to_have_attribute("href", base + "&variant=modified")
            base += "&variant=original"
        else:
            expect(modified).to_have_count(0)
        expect(reader.get_by_label("Download original")).to_have_attribute("href", base)

    previous = ("My custom title", "Total 18.9S", "before")

    def queue():
        expect(action).to_be_enabled()
        with page.expect_response(
            "**/api/v1/documents/7/reprocess?revision=before"
        ) as queued:
            action.click()
        assert queued.value.status == 202
        expect(reader.locator(".reader > header .status:not(.failed)")).to_be_visible()
        expect(action).to_be_disabled()
        expect(failure).to_be_hidden()
        readable(*previous)

    # Release each replacement only once the pending state is visible.
    readable(*previous)
    queue()
    del doc["processing_stage"]
    doc["reprocess_failed"] = True
    expect(failure).to_be_visible(timeout=10000)
    readable(*previous)

    queue()
    with page.expect_response("**/api/v1/documents/7/file?revision=after", timeout=10000):
        del doc["processing_stage"]
        doc.update(title="Woodland Cinema receipt", revision="after", modified=True)
    readable("Woodland Cinema receipt", "Total 18.95", "after")
    expect(action).to_be_enabled()
    expect(failure).to_be_hidden()
    reader.get_by_label("Close reader").click()
    expect(card.locator("strong")).to_have_text(
        "Woodland Cinema receipt", timeout=10000
    )
    assert attempts == ["before", "before"] and not errors, (attempts, errors)
    browser.close()
    print("Readable pending reprocessing, failure, retry and title replacement passed")
