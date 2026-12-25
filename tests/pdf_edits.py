"""Exercise PDF edits and merging in Chrome with an in-memory document library."""

import re
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from document_requests import document_params
from pdf_fixture import check_thumbnail, pdf, serve_pdf
from playwright.sync_api import expect, sync_playwright

DIST = Path(__file__).resolve().parents[1] / "frontend/dist"
SHEETS = ["Overview 🧾", "Balance", "Notes"]
PDF_TEXT = {
    "original": ["Source A", "Source B", "Source C"],
    "revised": ["Source B", "Source A"],
    "merged": ["Attachment", "Source B", "Source A"],
    "packet": ["Source B", "Source A", "Attachment"],
}


def document(number, title, headings, revision="original"):
    text, ranges = "", []
    for page, heading in enumerate(headings, 1):
        if text:
            text += "\n\n"
        start = len(text)
        text += "## " + heading
        ranges.append({"page": page, "start": start, "end": len(text)})
    return {
        "id": number,
        "revision": revision,
        "title": title,
        "pages": len(headings),
        "content": text,
        "page_ranges": ranges,
        "status": "ready",
        "original": True,
        "mime": "application/pdf",
        "date": "2026-03-01",
        "snippet": "",
        "images": [],
        "collection_ids": [],
    }


documents = {
    1: document(1, "Binder", SHEETS),
    2: document(2, "Attachment", ["Cover"]) | {"mime": "image/png"},
    3: document(3, "Missing", ["Missing"]) | {"original": False},
}
edits, merges, errors = [], [], []
pending = []


def serve(route):
    request = route.request
    url = urlsplit(request.url)
    if url.netloc != "localhost":
        errors.append(request.url)
        return route.abort()
    if url.path == "/":
        return route.fulfill(path=DIST / "index.html")
    if url.path.startswith("/assets/"):
        return route.fulfill(path=DIST / "assets" / Path(url.path).name)
    if url.path == "/api/v1/collections":
        return route.fulfill(json={"collections": []})
    if url.path == "/api/v1/metrics/search" and request.method == "POST":
        return route.fulfill(status=204)
    if (params := document_params(request, url)) is not None:
        q = params.get("q", "").lower()
        ids = params.get("ids", "").split(",")
        rows = [
            {
                k: v
                for k, v in doc.items()
                if k not in ("content", "images", "page_ranges")
            }
            for doc in documents.values()
            if q in doc["title"].lower() and (ids == [""] or str(doc["id"]) in ids)
        ]
        return route.fulfill(json={"documents": rows, "total": len(rows)})
    if url.path == "/api/v1/documents/1/pages" and request.method == "PUT":
        edits.append(request.post_data_json)
        if len(edits) == 1:
            return route.fulfill(status=503, json={"detail": "Title generation failed"})
        documents[1] = document(1, "Revised binder", [SHEETS[1], SHEETS[0]], "revised")
        documents[1].update(modified=True, processing_stage="indexing")
        return route.fulfill(json=documents[1])
    if url.path == "/api/v1/documents/merge" and request.method == "POST":
        merges.append((request.post_data_json, request.headers.get("idempotency-key")))
        if len(merges) == 1:
            pending.append(route)
            return
        if len(merges) == 2:
            # The server committed the new document but the acknowledgement was lost.
            documents[4] = document(
                4, "Combined", ["Cover", SHEETS[1], SHEETS[0]], "merged"
            )
            return route.abort("connectionreset")
        if len(merges) == 3:
            return route.fulfill(
                json=documents[4], headers={"Idempotency-Replayed": "true"}
            )
        documents[5] = document(
            5, "Final packet", [SHEETS[1], SHEETS[0], "Cover"], "packet"
        )
        if request.post_data_json["delete_sources"]:
            for source in request.post_data_json["sources"]:
                del documents[source["id"]]
        return route.fulfill(status=201, json=documents[5])
    if re.fullmatch(r"/api/v1/documents/\d+", url.path) and request.method == "GET":
        return route.fulfill(json=documents[int(url.path.split("/")[-1])])
    if url.path.endswith("/file"):
        doc = documents[int(url.path.split("/")[-2])]
        params = parse_qs(url.query)
        if "variant" in params:
            version = params["variant"][0]
            assert version in ("original", "modified")
            assert doc["id"] == 1 and params["revision"] == ["revised"]
            return route.fulfill(
                content_type="application/pdf",
                headers={
                    "Content-Disposition": f'attachment; filename="{version}.pdf"'
                },
                body=pdf(PDF_TEXT["original" if version == "original" else "revised"]),
            )
        return serve_pdf(route, doc, PDF_TEXT[doc["revision"]])
    if url.path.endswith("/thumbnail"):
        check_thumbnail(url, documents[int(url.path.split("/")[-2])])
        return route.fulfill(
            content_type="image/svg+xml",
            body='<svg xmlns="http://www.w3.org/2000/svg" width="300" height="400"/>',
        )
    errors.append((request.method, request.url))
    return route.abort()


def button(scope, label):
    return scope.get_by_role("button", name=label, exact=True)


def check_draft(reader, order):
    expect(reader.locator(".pdf-page")).to_have_count(len(order))
    for i, source in enumerate(order, 1):
        expect(reader.locator(f'.pdf-page[data-page="{i}"]')).to_have_attribute(
            "data-source-page", str(source)
        )
    expect(reader.locator(".ocr-page h2")).to_have_text([SHEETS[n - 1] for n in order])


def check_edit(page, reader):
    page.locator(".item .document").filter(has_text="Binder").click()
    check_draft(reader, [1, 2, 3])
    expect(reader.get_by_role("link", name="Download original")).to_have_attribute(
        "href", "/api/v1/documents/1/file?revision=original"
    )
    expect(reader.get_by_role("link", name="Download modified")).to_have_count(0)
    first = reader.locator('.pdf-page[data-page="1"] .textLayer')
    second = reader.locator('.pdf-page[data-page="2"] .textLayer')
    expect(first).to_have_text("Source A")
    # Drag from ordinary reading mode. Keyboard actions operate on the
    # focused thumbnail, including after the first move changes its number.
    button(reader, "Go to page 1").drag_to(button(reader, "Go to page 2"))
    check_draft(reader, [2, 1, 3])
    expect(second).to_have_text("Source A")
    button(reader, "Go to page 2").press("Alt+ArrowDown")
    check_draft(reader, [2, 3, 1])
    button(reader, "Go to page 3").press("Delete")
    check_draft(reader, [2, 3])
    button(reader, "Go to page 2").press("Control+z")
    check_draft(reader, [2, 3, 1])
    button(reader, "Cancel").click()
    button(reader, "Edit pages").click()
    expect(button(reader, "Save")).to_be_disabled()
    button(reader, "Go to page 2").drag_to(button(reader, "Go to page 1"))
    check_draft(reader, [2, 1, 3])
    button(reader, "Undo").click()
    check_draft(reader, [1, 2, 3])
    button(reader, "Remove page 3").click()
    button(reader, "Remove page 2").click()
    check_draft(reader, [1])
    expect(button(reader, "Remove page 1")).to_be_disabled()
    button(reader, "Cancel").click()
    check_draft(reader, [1, 2, 3])
    assert not edits

    button(reader, "Edit pages").click()
    button(reader, "Move page 2 up").click()
    button(reader, "Remove page 3").click()
    check_draft(reader, [2, 1])
    button(reader, "Save").click()
    expect(reader.get_by_role("alert")).to_have_text("Title generation failed")
    check_draft(reader, [2, 1])
    with (
        page.expect_request("**/api/v1/documents/1/file?revision=revised"),
        page.expect_request(
            lambda req: urlsplit(req.url).path == "/api/v1/documents/1/thumbnail"
            and parse_qs(urlsplit(req.url).query)
            == {"page": ["1"], "width": ["212"], "revision": ["revised"]}
        ),
    ):
        button(reader, "Save").click()
    expect(reader.locator(".title h2")).to_have_text("Revised binder")
    assert edits == [{"revision": "original", "pages": [2, 1]}] * 2
    expect(reader.locator(".pdf-page")).to_have_count(2)
    expect(reader.locator(".ocr-page h2")).to_have_text([SHEETS[1], SHEETS[0]])
    expect(first).to_have_text("Source B")
    expect(second).to_have_text("Source A")
    expect(reader.locator(".pdf-thumb img").first).to_have_js_property("naturalWidth", 300)
    # Native download requests can bypass Chrome's page routing. Fetch the
    # exact link in the page so only the in-memory responder handles it.
    for variant, revision in (("original", "original"), ("modified", "revised")):
        link = reader.get_by_role("link", name=f"Download {variant}")
        expect(link).to_have_attribute("download", "")
        content = link.evaluate(
            "async a => [...new Uint8Array(await (await fetch(a.href)).arrayBuffer())]"
        )
        assert bytes(content) == pdf(PDF_TEXT[revision])
    expect(reader.get_by_role("status")).to_have_text("Indexing for search")
    button(reader, "Close reader").click()
    binder = page.locator(".item .document").filter(has_text="Revised binder")
    expect(binder.get_by_role("status")).to_have_text("Indexing for search")
    # The document finishes after the reader closes and the document
    # leaves the current search. Observe completion via a summary request.
    del documents[1]["processing_stage"]
    with page.expect_response(lambda r: "ids=1" in r.url, timeout=8000):
        page.get_by_label("Search documents").fill("attachment")
    expect(page.locator(".item .document")).to_have_count(1)
    page.get_by_label("Clear search").click()
    expect(binder).to_be_visible()
    expect(binder.get_by_role("status")).to_have_count(0)
    binder.click()


def check_merge(page, reader):
    button(reader, "Merge documents").click()
    dialog = page.get_by_role("dialog", name="Merge documents")
    order = dialog.get_by_role("list", name="Merge order")
    submit = button(dialog, "Merge into PDF")
    delete = dialog.get_by_role("checkbox", name="Delete source documents")
    available = dialog.get_by_role("list", name="Available documents")
    expect(delete).to_be_checked()
    expect(order.locator("li")).to_have_count(1)
    expect(submit).to_be_disabled()
    expect(dialog.get_by_role("checkbox", name="Missing")).to_be_disabled()
    with page.expect_request("**/api/v1/documents/search") as search:
        dialog.get_by_role("searchbox").fill("  attachment  ")
    body = search.value.post_data_json
    assert body["q"] == "attachment" and body["sort"] == "recent"
    assert body.get("semantic", False) is False
    expect(available.get_by_role("checkbox")).to_have_count(1)
    dialog.get_by_role("checkbox", name="Attachment").click()
    button(order, "Move Attachment up").click()
    expect(order.locator("li").first).to_have_attribute("data-id", "2")
    with page.expect_request("**/api/v1/documents/merge"):
        submit.click()
    expect(delete).to_be_disabled()
    pending.pop().fulfill(status=503, json={"detail": "Please retry"})
    expect(dialog.get_by_role("alert")).to_have_text("Please retry")
    delete.uncheck()
    expect(dialog.get_by_role("alert")).to_be_hidden()
    submit.click()
    expect(dialog.get_by_role("alert")).to_be_visible()
    submit.click()
    expect(dialog).to_be_hidden()
    expect(reader.locator(".title h2")).to_have_text("Combined")
    expect(reader.locator('.pdf-page[data-page="1"] .textLayer')).to_have_text(
        "Attachment"
    )
    expect(reader.locator(".ocr-page h2")).to_have_text(["Cover", SHEETS[1], SHEETS[0]])
    sources = [{"id": 2, "revision": "original"}, {"id": 1, "revision": "revised"}]
    assert merges[0][0] == {"sources": sources, "delete_sources": True}
    assert merges[1][0] == {"sources": sources, "delete_sources": False}
    assert merges[0][1] and merges[1][1] and merges[0][1] != merges[1][1]
    assert len(merges) == 3 and merges[1] == merges[2]
    button(reader, "Close reader").click()
    for title in ("Revised binder", "Attachment", "Combined"):
        expect(
            page.locator(".item .document").get_by_text(title, exact=True)
        ).to_be_visible()

    page.set_viewport_size({"width": 390, "height": 760})
    button(page, "Merge documents").click()
    expect(dialog).to_be_visible()
    expect(delete).to_be_checked()
    expect(delete).to_be_in_viewport()
    expect(submit).to_be_disabled()
    assert dialog.evaluate("el => el.scrollWidth <= el.clientWidth")
    button(dialog, "Cancel").click()
    expect(dialog).to_be_hidden()
    page.locator(".item .document").filter(has_text="Combined").click()
    button(reader, "Show thumbnails").click()
    button(reader, "Edit pages").click()
    button(reader, "Move page 2 up").click()
    button(reader, "Remove page 3").click()
    button(reader, "Hide thumbnails").click()
    button(reader, "OCR text").click()
    expect(reader.locator(".ocr-page h2")).to_have_text([SHEETS[1], "Cover"])
    button(reader, "Cancel").click()
    expect(reader.locator(".ocr-page h2")).to_have_text(["Cover", SHEETS[1], SHEETS[0]])
    assert len(edits) == 2
    button(reader, "Close reader").click()

    # A new merge defaults to deleting both inputs. Keep unrelated stars,
    # replace the open source, and remove stale entries from the picker.
    page.set_viewport_size({"width": 1280, "height": 900})
    for title in ("Revised binder", "Attachment", "Combined"):
        item = page.locator(".item").filter(has_text=title)
        button(item, "Add to starred").click()
    page.locator(".item .document").filter(has_text="Revised binder").click()
    button(reader, "Merge documents").click()
    expect(delete).to_be_checked()
    available.get_by_role("checkbox", name="Attachment").click()
    submit.click()
    expect(reader.locator(".title h2")).to_have_text("Final packet")
    assert merges[3][0] == {"sources": sources[::-1], "delete_sources": True}
    assert merges[3][1] and merges[3][1] != merges[2][1]
    expect(reader.locator('.pdf-page[data-page="1"] .textLayer')).to_have_text(
        "Source B"
    )
    button(reader, "Close reader").click()
    expect(page.locator(".item .document strong")).to_have_text(
        ["Missing", "Combined", "Final packet"]
    )
    assert page.evaluate("JSON.parse(localStorage.getItem('loom.stars'))") == [4]
    button(page, "Starred 1").click()
    expect(page.locator(".item .document strong")).to_have_text(["Combined"])
    button(page, "Merge documents").click()
    expect(available.get_by_role("checkbox", name="Final packet")).to_be_visible()
    expect(available.get_by_role("checkbox", name="Attachment")).to_have_count(0)
    expect(available.get_by_role("checkbox", name="Revised binder")).to_have_count(0)
    button(dialog, "Cancel").click()


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(channel="chrome")
    page = browser.new_page(
        viewport={"width": 1280, "height": 900}, service_workers="block"
    )
    page.context.route("**/*", serve)
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.goto("http://localhost/")
    page.evaluate(
        """() => {
          window.sawUpload = false;
          new MutationObserver(records => {
            for (const change of records) for (const node of change.addedNodes) {
              if (node.matches?.('.file-drop')) window.sawUpload = true;
            }
          }).observe(document.body, {childList:true, subtree:true})
        }"""
    )
    reader = page.get_by_role("dialog", name="Document reader")
    check_edit(page, reader)
    check_merge(page, reader)
    assert not page.evaluate("window.sawUpload")
    assert not errors, errors
    browser.close()
    print("Page edits, downloads, merge retries and source retention options passed")
