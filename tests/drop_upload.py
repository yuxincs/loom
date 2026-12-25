"""Drop files and read a PDF mid-processing in Chrome with every request intercepted."""

import base64
import mimetypes
import re
from collections import defaultdict
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from pdf_fixture import check_thumbnail, serve_pdf
from playwright.sync_api import expect, sync_playwright

ROOT = Path(__file__).resolve().parents[1]
DIST = ROOT / "frontend/dist"
FIXTURES = ROOT / "backend/tests/backend/fixtures"
documents = {}
attempts = defaultdict(list)
errors = []
held_lists = []
hold_grid = False
held_transfers = []


def upload(route):
    request = route.request
    (name,) = re.findall(rb'name="file"; filename="([^"]+)"', request.post_data_buffer)
    name = name.decode()
    key = request.headers["idempotency-key"]
    assert key and b'name="title"' not in request.post_data_buffer
    attempts[name].append(key)
    if name == "hotel.jpg" and len(attempts[name]) == 1:
        return route.abort("connectionreset")
    if name == "march.pdf":
        held_transfers.append(route)
        return
    accept(route, name)


def accept(route, name):
    pending = name == "bicycle.pdf"
    doc = {
        "id": len(documents) + 1,
        "revision": f"upload-{len(documents) + 1}",
        "title": "Processing document" if pending else name,
        "status": "processing" if pending else "ready",
        "original": True,
        "mime": mimetypes.guess_type(name)[0],
        "pages": 2 if pending else 1,
        "date": "2026-03-01",
        "collection_ids": [],
        "snippet": "",
        "content": "",
        "images": [],
    }
    if pending:
        doc["processing_stage"] = "ocr"
    documents[doc["id"]] = doc
    route.fulfill(status=201, json=doc)


def serve(route):
    url = urlsplit(route.request.url)
    if url.netloc != "localhost":
        errors.append(url.netloc)
        return route.abort()
    if url.path == "/":
        return route.fulfill(path=DIST / "index.html")
    if url.path.startswith("/assets/"):
        return route.fulfill(path=DIST / "assets" / Path(url.path).name)
    if url.path == "/api/v1/collections":
        return route.fulfill(json={"collections": []})
    if url.path == "/api/v1/documents":
        if route.request.method == "POST":
            return upload(route)
        ids = parse_qs(url.query).get("ids")
        rows = [
            {
                k: v
                for k, v in doc.items()
                if k not in ("content", "images", "page_ranges")
            }
            for i, doc in reversed(documents.items())
            if not ids or str(i) in ids[0].split(",")
        ]
        result = {"total": len(rows), "documents": rows}
        if hold_grid and not ids:
            held_lists.append((route, result))
            return
        return route.fulfill(json=result)
    if re.fullmatch(r"/api/v1/documents/\d+", url.path):
        return route.fulfill(json=documents[int(url.path.split("/")[-1])])
    if url.path.endswith("/file"):
        return serve_pdf(route, documents[int(url.path.split("/")[-2])])
    if url.path.endswith("/thumbnail"):
        check_thumbnail(url, documents[int(url.path.split("/")[-2])])
        return route.fulfill(
            content_type="image/svg+xml",
            body='<svg xmlns="http://www.w3.org/2000/svg" width="300" height="400"/>',
        )
    return route.abort()


def drag(target, *names):
    """Send the same browser DataTransfer through enter, over and drop or leave."""
    payload = [
        (
            name,
            base64.b64encode((FIXTURES / name).read_bytes()).decode()
            if name != "empty.pdf"
            else "",
        )
        for name in names
    ]
    transfer = target.evaluate_handle(
        """(node, files) => {
          const data = new DataTransfer();
          for (const [name, content] of files) {
            const bytes = Uint8Array.from(atob(content), x => x.charCodeAt(0));
            const type = name.endsWith('.jpg') ? 'image/jpeg' : 'application/pdf';
            data.items.add(new File([bytes], name, {type}));
          }
          if (!files.length) data.setData('text/uri-list', 'https://example.invalid');
          return data;
        }""",
        payload,
    )

    def send(event):
        return target.evaluate(
            """(node, [type, dataTransfer]) => !node.dispatchEvent(new DragEvent(type,
               {bubbles: true, cancelable: true, dataTransfer}))""",
            [event, transfer],
        )

    send("dragenter")
    assert send("dragover") == bool(names)
    return send


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(channel="chrome")
    page = browser.new_page(
        viewport={"width": 1280, "height": 900}, service_workers="block"
    )
    page.context.route("**/*", serve)
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.goto("http://localhost/")
    overlay = page.locator(".file-drop")
    sidebar = page.locator("aside")
    link = drag(sidebar)
    expect(overlay).to_be_hidden()
    assert not link("drop")
    leave = drag(page.locator("header.top"), "bicycle.pdf")
    expect(overlay).to_be_visible()
    assert overlay.evaluate("el => el.getAnimations({ subtree: true }).length > 0")
    assert overlay.evaluate(
        "el => el.offsetWidth >= innerWidth && el.offsetHeight >= innerHeight"
    )
    leave("dragleave")
    expect(overlay).to_be_hidden()
    assert not attempts

    # The page is a drop target even over navigation. No upload form is required.
    expect(page.get_by_text("No documents found.", exact=False)).to_be_visible()
    hold_grid = True
    drop = drag(sidebar, "bicycle.pdf")
    expect(overlay).to_contain_text("Drop to upload")
    assert drop("drop")
    expect(overlay).to_be_hidden()
    card = page.locator(".item .document")
    ocr = re.compile("ocr|reading|extracting", re.IGNORECASE)
    # The POST response alone must be enough to render a clickable item.
    expect(card.locator("strong")).to_have_text("bicycle.pdf")
    expect(card.locator(".status")).to_contain_text(ocr)
    expect(card.locator(".preview img")).to_have_js_property("naturalWidth", 300)
    card.click()
    hold_grid = False
    assert held_lists
    for route, result in held_lists:
        route.fulfill(json=result)
    reader = page.get_by_role("dialog", name="Document reader")
    progress = reader.locator(".reader > header .status")
    expect(progress).to_contain_text(ocr)
    expect(reader.locator(".title h2")).to_have_text("bicycle.pdf")
    reader.get_by_role("button", name="Delete document", exact=True).click()
    confirm = page.get_by_role("dialog", name="Delete document?")
    expect(confirm).to_contain_text("bicycle.pdf")
    confirm.get_by_role("button", name="Cancel").click()
    first = reader.locator('.pdf-page[data-page="1"]')
    expect(first.locator(".pdf-surface canvas")).to_be_visible()
    expect(first.locator(".textLayer")).to_have_text("Selectable sheet 1")
    expect(reader.locator(".ocr-pending")).to_have_count(2)
    reader.get_by_label("Go to page 2").click()
    expect(reader.locator(".pdf-location span")).to_have_text("2 of 2")

    # Do not close or reload the reader. A ready document can still be indexing.
    pdf = documents[1]
    pdf.update(
        title="Bicycle receipt",
        status="ready",
        processing_stage="indexing",
        content="Purchase\n\nWarranty",
        page_ranges=[
            {"page": 1, "start": 0, "end": 8},
            {"page": 2, "start": 10, "end": 18},
        ],
    )
    indexing = re.compile("indexing", re.IGNORECASE)
    expect(progress).to_contain_text(indexing, timeout=10000)
    expect(card.locator(".status")).to_contain_text(indexing)
    expect(reader.locator(".title h2")).to_have_text(pdf["title"])
    expect(reader.locator('.ocr-page[data-page="2"]')).to_contain_text("Warranty")
    expect(reader.locator(".pdf-location span")).to_have_text("2 of 2")
    expect(reader.locator(".ocr-pending")).to_have_count(0)
    pdf["processing_stage"] = "matching"
    matching = re.compile("matching", re.IGNORECASE)
    expect(progress).to_contain_text(matching, timeout=10000)
    expect(card.locator(".status")).to_contain_text(matching)
    del pdf["processing_stage"]
    expect(progress).to_have_count(0, timeout=10000)
    expect(card.locator(".status")).to_have_count(0)
    expect(card.locator("strong")).to_have_text(pdf["title"])

    # A drop on the open reader can contain successes, invalid files and retries.
    sheet = reader.locator('.pdf-page[data-page="2"] .pdf-surface canvas')
    expect(sheet).to_be_visible()
    drop = drag(sheet, "ledger.pdf", "empty.pdf", "hotel.jpg")
    expect(overlay).to_be_visible()
    assert drop("drop")
    expect(overlay).to_be_hidden()
    expect(reader.locator(".upload-tray .transfer-open")).to_contain_text("ledger.pdf")
    expect(reader.get_by_role("button", name="Retry")).to_be_visible()
    page.get_by_label("Close reader").click()
    expect(card).to_have_count(2)
    expect(page.get_by_text(re.compile("file is empty", re.IGNORECASE))).to_be_visible()
    page.get_by_role("button", name=re.compile("retry", re.IGNORECASE)).click()
    expect(card).to_have_count(3)
    assert {name: len(keys) for name, keys in attempts.items()} == {
        "bicycle.pdf": 1,
        "ledger.pdf": 1,
        "hotel.jpg": 2,
    }
    assert attempts["hotel.jpg"][0] == attempts["hotel.jpg"][1]
    assert len({keys[0] for keys in attempts.values()}) == 3

    # Dropping inside the explicit form keeps the draft and awaits submission.
    page.get_by_role("button", name="Upload document", exact=True).click()
    form = page.get_by_role("dialog", name="Upload document")
    title = form.get_by_placeholder("Suggest a title automatically")
    title.fill("Draft")
    assert drag(form.locator(".dropzone"), "bicycle.pdf")("drop")
    expect(form.locator(".dropzone")).to_contain_text("bicycle.pdf")
    expect(title).to_have_value("Draft")
    form.get_by_role("button", name="Cancel").click()
    expect(form).to_be_hidden()
    assert len(attempts["bicycle.pdf"]) == 1

    # A slow upload must not hold back a second document. Exercise the
    # multi-selection form and its Open action without waiting for the batch.
    page.emulate_media(reduced_motion="reduce")
    page.get_by_role("button", name="Upload document", exact=True).click()
    choose = drag(form.locator(".dropzone"), "march.pdf", "january.png")
    expect(overlay).to_be_visible()
    assert not overlay.evaluate("el => el.getAnimations({ subtree: true }).length")
    assert choose("drop")
    form.get_by_role("button", name="Upload 2 files").click()
    expect(card).to_have_count(4)
    expect(page.locator(".transfer.sending")).to_contain_text("march.pdf")
    expect(page.locator(".item .document strong").first).to_have_text("january.png")
    assert len(held_transfers) == 1
    accept(held_transfers.pop(), "march.pdf")
    expect(card).to_have_count(5)
    page.locator(".transfer-open").filter(has_text="march.pdf").click()
    expect(reader.locator(".title h2")).to_have_text("march.pdf")
    assert len(attempts["march.pdf"]) == len(attempts["january.png"]) == 1
    assert not errors, errors
    browser.close()
    print(
        "Whole-page file drops, early PDF preview, processing stages and retries passed"
    )
