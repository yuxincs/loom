"""Verify duplicate uploads, match navigation and orientation in isolated Chrome."""

import re
from math import radians, tan
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from document_requests import document_params
from pdf_fixture import check_thumbnail, serve_pdf
from playwright.sync_api import expect, sync_playwright

ROOT = Path(__file__).resolve().parents[1]
DIST = ROOT / "frontend/dist"
FIXTURES = ROOT / "backend/tests/backend/fixtures"
errors, held = [], []
pause = False


def document(number, title):
    return {
        "id": number,
        "title": title,
        "revision": f"revision-{number}",
        "status": "ready",
        "date": "2026-03-01",
        "mime": "application/pdf",
        "original": True,
        "pages": 2,
        "collection_ids": [],
        "images": [],
        "content": "First\n\nSecond",
        "page_ranges": [
            {"page": 1, "start": 0, "end": 5},
            {"page": 2, "start": 7, "end": 13},
        ],
    }


# The reused file is outside the first cached batch of 80 documents.
docs = {i: document(i, f"Other {i}") for i in range(1, 81)}
docs[2]["title"] = "Archive-" + "X" * 152
docs[81] = document(81, "March invoice")
docs[82] = document(82, "Archived invoice")
docs[83] = document(83, "Invoice photo") | {"mime": "image/png", "pages": 1}
docs[84] = document(84, "Processing document") | {
    "status": "processing",
    "processing_stage": "ocr",
    "content": "",
    "page_ranges": [],
}
for i in (81, 82, 83):
    docs[i]["modified"] = True
    docs[i]["page_corrections"] = [
        {"page": 1, "clockwise": 90, "confidence": 0.98, "deskew": 0}
    ]
    if docs[i]["pages"] == 2:
        docs[i]["page_corrections"].append(
            {"page": 2, "clockwise": 0, "confidence": 0.96, "deskew": -4}
        )


def matches(number):
    group = {81, 82, 83} & docs.keys()
    return [
        {k: docs[i][k] for k in ("id", "title", "date")}
        | {"kind": "text" if 83 in (number, i) else "file"}
        for i in sorted(group - {number})
        if number in group
    ]


def detail(number):
    return docs[number] | {"duplicate_matches": matches(number)}


def listing(route, params):
    ids = params.get("ids", "").split(",")
    start, limit = params["offset"], params["limit"]
    rows, total = [], 0
    for i, doc in docs.items():
        count = len(matches(i))
        total += bool(count)
        if params.get("duplicates") and not count:
            continue
        if ids != [""] and str(i) not in ids:
            continue
        if params.get("q", "").lower() not in doc["title"].lower():
            continue
        row = {
            k: v
            for k, v in doc.items()
            if k not in ("content", "images", "page_ranges", "page_corrections")
        }
        rows.append(row | {"duplicate_count": count})
    route.fulfill(
        json={
            "documents": rows[start : start + limit],
            "total": len(rows),
            "duplicate_total": total,
        }
    )


def serve(route):
    req = route.request
    url = urlsplit(req.url)
    if url.netloc != "localhost":
        errors.append(req.url)
        return route.abort()
    if url.path == "/":
        return route.fulfill(path=DIST / "index.html")
    if url.path.startswith("/assets/"):
        return route.fulfill(path=DIST / "assets" / Path(url.path).name)
    if url.path == "/api/v1/collections":
        return route.fulfill(json={"collections": []})
    if url.path == "/api/v1/metrics/search":
        return route.fulfill(status=204)
    if (params := document_params(req, url)) is not None:
        if pause and "ids" not in params:
            held.append((route, params))
            return
        return listing(route, params)
    if url.path == "/api/v1/documents" and req.method == "POST":
        assert req.headers["idempotency-key"]
        (name,) = re.findall(rb'name="file"; filename="([^"]+)"', req.post_data_buffer)
        if name == b"new.pdf":
            docs[85] = document(85, "New document")
            return route.fulfill(
                json=detail(85), headers={"Idempotency-Replayed": "true"}
            )
        number = 84 if name == b"waiting.pdf" else 81
        return route.fulfill(json=detail(number) | {"upload_duplicate": True})
    if re.fullmatch(r"/api/v1/documents/\d+", url.path):
        number = int(url.path.split("/")[-1])
        if number not in docs:
            return route.fulfill(status=404, json={"detail": "Document removed."})
        if req.method == "DELETE":
            del docs[number]
            return route.fulfill(status=204)
        return route.fulfill(json=detail(number))
    if url.path.endswith("/file"):
        return serve_pdf(route, docs[int(url.path.split("/")[-2])])
    if url.path.endswith("/thumbnail"):
        doc = docs[int(url.path.split("/")[-2])]
        check_thumbnail(url, doc)
        params = parse_qs(url.query)
        assert params["revision"] == [doc["revision"]]
        # Distinct sizes verify the displayed blobs, including cache hits when
        # switching back to the corrected thumbnails.
        width = 300
        if params.get("width") == ["212"]:
            assert params.get("original") in (None, ["true"])
            width = 201 if params.get("original") else 202
        return route.fulfill(
            content_type="image/svg+xml",
            body=f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="400"/>',
        )
    errors.append((req.method, req.url))
    route.abort()


def button(scope, label):
    return scope.get_by_role("button", name=label, exact=True)


def check_delete_popup(page, reader):
    trigger = button(reader, "Delete document")
    trigger.click()
    dialog = page.get_by_role("dialog", name="Delete document?")
    expect(dialog).to_contain_text(docs[2]["title"])
    expect(button(dialog, "Cancel")).to_be_focused()
    for width, height in [(1280, 900), (390, 844), (568, 320), (320, 220)]:
        page.set_viewport_size({"width": width, "height": height})
        expect(dialog.get_by_role("heading")).to_be_in_viewport(ratio=1)
        for label in ("Cancel", "Delete"):
            expect(button(dialog, label)).to_be_in_viewport(ratio=1)
        # The reader remains the only modal. Very short windows may need
        # to center the popup to keep both actions reachable.
        assert dialog.evaluate("""d => {
            const box = d.getBoundingClientRect()
            const anchor = d.previousElementSibling.getBoundingClientRect()
            return d.matches(':popover-open') && document.querySelectorAll(':modal').length === 1 &&
                (innerHeight < 400 || Math.abs(box.top - anchor.bottom - 8) < 2) &&
                box.left >= 11 && box.right <= innerWidth - 11 &&
                box.top >= 11 && box.bottom <= innerHeight - 11 &&
                box.width <= 340 && box.height <= 270 && d.scrollWidth === d.clientWidth
        }"""), (width, height)
    page.keyboard.press("Escape")
    expect(dialog).to_be_hidden()
    expect(trigger).to_be_focused()
    page.set_viewport_size({"width": 1280, "height": 900})
    trigger.click()
    expect(dialog).to_be_visible()
    reader.locator(".title h2").click()
    expect(dialog).to_be_hidden()
    expect(reader).to_be_visible()
    # A failed deletion keeps the reader and popup usable. Keep the
    # failure local to this request so the normal success path runs later.
    def fail_once(route):
        assert route.request.method == "DELETE"
        route.fulfill(status=503, json={"detail": "Please retry"})

    page.route("**/api/v1/documents/2", fail_once, times=1)
    trigger.click()
    button(dialog, "Delete").click()
    expect(dialog.get_by_role("alert")).to_have_text("Please retry")
    expect(dialog.get_by_role("alert")).to_be_in_viewport(ratio=1)
    expect(button(dialog, "Delete")).to_be_enabled()
    button(dialog, "Cancel").click()
    expect(dialog).to_be_hidden()
    assert 2 in docs
    button(reader, "Close reader").click()


def check_collection_popup(page):
    entries = [{"id": 6, "name": "Work notes", "count": 1, "description": None}]

    def collections(route):
        if route.request.url.endswith("/6"):
            assert route.request.method == "DELETE"
            entries.clear()
            return route.fulfill(status=204)
        assert route.request.method == "GET"
        route.fulfill(json={"collections": entries})

    page.route("**/api/v1/collections**", collections)
    page.reload()
    page.locator("nav button").filter(has_text="Work notes").click()
    button(page, "Edit collection").click()
    editor = page.get_by_role("dialog", name="Edit collection")
    name = editor.get_by_label("Name", exact=True)
    name.fill("Unsaved name")
    trigger = button(editor, "Delete collection")
    trigger.click()
    confirm = page.get_by_role("dialog", name="Delete collection?")
    expect(confirm).to_contain_text("All documents will stay in your library")
    expect(button(confirm, "Cancel")).to_be_focused()
    assert confirm.evaluate("""d => d.matches(':popover-open') &&
        d.getBoundingClientRect().bottom < d.previousElementSibling.getBoundingClientRect().top""")
    button(confirm, "Cancel").click()
    expect(name).to_have_value("Unsaved name")
    assert entries
    trigger.click()
    button(confirm, "Delete").click()
    expect(editor).to_be_hidden()
    assert not entries


def check_pdf_bounds(reader, original):
    # Page 1 is rotated by a quarter turn. Page 2 expands just enough to
    # contain the tilted sheet. Both still follow the original page IDs.
    tilt = tan(radians(4))
    ratios = [3 / 4, 3 / 4] if original else [4 / 3, (3 + 4 * tilt) / (4 + 3 * tilt)]
    for source in (1, 2):
        sheet = reader.locator(f'.pdf-page[data-source-page="{source}"]')
        expect(sheet.locator(".textLayer")).to_have_text(f"Selectable sheet {source}")
    reader.page.wait_for_function(
        """ratios => ratios.every((ratio, i) => {
          const paper = document.querySelector(
            '.pdf-page[data-source-page="' + (i+1) + '"] .paper')
          const text = paper?.querySelector('.textLayer span')?.getBoundingClientRect()
          if (!text?.height || !paper.querySelector('.pdf-surface canvas')?.width) return false
          const box = paper.getBoundingClientRect()
          return Math.abs(box.width / box.height - ratio) < .008 &&
            (text.height > text.width) === (ratio > 1)
        })""",
        arg=ratios,
    )


def check_orientation(reader, *, pdf=False):
    toggle = button(reader, "Original orientation")
    images = reader.locator(".pdf-thumb img" if pdf else ".paper img")
    expect(images).to_have_count(2 if pdf else 1)
    for step, enabled in enumerate((False, True, False)):
        if step:
            toggle.click()
        expect(toggle).to_have_attribute("aria-pressed", str(enabled).lower())
        if pdf:
            check_pdf_bounds(reader, enabled)
            for image in images.all():
                expect(image).to_have_js_property("naturalWidth", 201 if enabled else 202)
        else:
            params = parse_qs(urlsplit(images.get_attribute("src")).query)
            assert params.get("original") == (["true"] if enabled else None)
            assert params.get("revision")
        # The orientation toggle is for the reader only. It must never
        # change which version of the file either download link offers.
        for variant in ("original", "modified"):
            link = reader.get_by_role("link", name=f"Download {variant}")
            expect(link).to_be_in_viewport()
            params = parse_qs(urlsplit(link.get_attribute("href")).query)
            assert params["variant"] == [variant]
            assert "original" not in params


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(channel="chrome")
    page = browser.new_page(
        viewport={"width": 1280, "height": 900}, service_workers="block"
    )
    page.context.route("**/*", serve)
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.goto("http://localhost/")
    cards = page.locator(".item .document")
    reader = page.get_by_role("dialog", name="Document reader")
    picker = page.get_by_role("dialog", name="Duplicates")
    tray = page.locator(".transfer-open")
    expect(cards.first).to_contain_text("Other 1")
    expect(button(page, "Duplicates 3")).to_be_visible()
    cards.nth(1).click()
    check_delete_popup(page, reader)

    # An existing document never gets a second row, even before refetch.
    pause = True
    button(page, "Upload document").click()
    form = page.get_by_role("dialog", name="Upload document")
    form.get_by_label("Document file").set_input_files(FIXTURES / "march.pdf")
    form.get_by_placeholder("Suggest a title automatically").fill("New label")
    with page.expect_request(
        lambda req: req.method == "GET" and urlsplit(req.url).path == "/api/v1/documents"
    ):
        button(form, "Upload").click()
    expect(tray).to_contain_text("Already in Loom")
    expect(button(page, "All documents 84")).to_be_visible()
    expect(cards.first).to_contain_text("Other 1")
    pause = False
    assert held
    for route, params in held:
        listing(route, params)
    tray.click()
    expect(reader.locator("h2").first).to_have_text("March invoice")
    button(reader, "Edit pages").click()
    button(reader, "Move page 2 up").click()
    expect(button(reader, "View duplicates")).to_be_disabled()
    check_orientation(reader, pdf=True)
    expect(reader.locator(".pdf-page").first).to_have_attribute("data-source-page", "2")
    button(reader, "Cancel").click()
    button(reader, "View duplicates").click()
    expect(picker).to_contain_text("Identical file")
    expect(picker).to_contain_text("Matching OCR text")
    picker.get_by_text("Invoice photo").click()
    expect(reader.locator(".title h2")).to_have_text("Invoice photo")
    page.set_viewport_size({"width": 390, "height": 760})
    check_orientation(reader)
    assert reader.evaluate("el => el.scrollWidth <= el.clientWidth")
    button(reader, "Close reader").click()

    # A replayed upload is a normal success, while a pending reuse keeps the
    # stored title. Both files are available immediately from the drop tray.
    page.locator(".top").evaluate("""el => {
        const dataTransfer = new DataTransfer();
        for (const name of ["waiting.pdf", "new.pdf"])
          dataTransfer.items.add(new File([name], name, {type:"application/pdf"}));
        el.dispatchEvent(new DragEvent("drop", {bubbles:true, dataTransfer}));
    }""")
    expect(tray).to_have_count(2)
    expect(tray.filter(has_text="new.pdf")).not_to_contain_text("Already in Loom")
    pending = tray.filter(has_text="waiting.pdf")
    expect(pending).to_contain_text("Already in Loom")
    pending.click()
    expect(reader.locator(".title h2")).to_have_text("Processing document")
    expect(reader.locator(".status")).to_have_text("Running OCR")
    docs[84] = document(84, "Finished")
    expect(reader.locator(".title h2")).to_have_text("Finished", timeout=8000)
    button(reader, "Close reader").click()

    page.set_viewport_size({"width": 1280, "height": 900})
    button(page, "Duplicates 3").click()
    expect(cards).to_have_count(3)
    expect(cards.locator(".duplicate-count")).to_have_text(["2", "2", "2"])
    with page.expect_request("**/api/v1/documents/search") as search:
        page.get_by_label("Search documents").fill("photo")
    assert search.value.post_data_json["duplicates"] is True
    expect(cards).to_have_count(1)
    expect(button(page, "Duplicates 3")).to_be_visible()
    expect(page.locator(".chip")).to_contain_text("Duplicates")
    button(page, "Clear search").click()
    expect(cards).to_have_count(3)
    cards.first.click()
    button(reader, "View duplicates").click()
    del docs[83]
    picker.get_by_text("Invoice photo").click()
    expect(picker.get_by_role("alert")).to_have_text("Document removed.")
    expect(picker.get_by_text("Invoice photo")).to_have_count(0)
    button(picker, "Close duplicates").click()
    expect(reader.locator(".title h2")).to_have_text("March invoice")
    button(reader, "Delete document").click()
    confirm = page.get_by_role("dialog", name="Delete document?")
    expect(confirm).to_contain_text("stored original and any edits")
    button(confirm, "Delete").click()
    expect(page.locator("main .empty")).to_contain_text("No duplicates found.")
    button(page, "View all documents").click()
    expect(page.locator("nav button").filter(has_text="Duplicates")).to_have_count(0)
    expect(button(page, "All documents 83")).to_be_visible()
    check_collection_popup(page)
    assert not errors, errors
    browser.close()
    print("Duplicate uploads, match navigation, draft safety and orientation passed")
