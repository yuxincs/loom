"""Exercise the built reader and library in Chrome without a running server."""

import re
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from document_requests import document_params
from pdf_fixture import EXTERNAL, check_thumbnail, serve_pdf
from playwright.sync_api import expect, sync_playwright

TOTAL = 1207
PAGES = 24
LONG_DOC, LONG_PAGES = 8, 180
DIST = Path(__file__).resolve().parents[1] / "frontend" / "dist"
SRC = "imgs/input_page_001/000_img_in_image_box_0_0_120_80.png"


def document(number):
    return {
        "id": number,
        "revision": f"catalog-{number}",
        "title": f"Catalog {number:04}",
        "date": "2026-01-01",
        "collection_ids": [],
        "pages": LONG_PAGES if number == LONG_DOC else PAGES,
        "mime": "application/pdf",
        "original": True,
        "snippet": "Sample text",
        "status": "ready",
    }


def transcript(count):
    text, ranges, images = "", [], []
    for n in range(1, count + 1):
        # A blank sheet, combining marks and emoji exercise physical page
        # numbering and Unicode scalar offsets independent of UTF-16 length.
        body = "" if n == 3 else f"## Receipt {n}\n\n🧾 Cafe\u0301 · 京都"
        if n in (1, 17):
            body += f"\n\n![Stamp {n}]({SRC})"
            images.append(
                {"id": 100 + n, "page": n, "src": SRC, "width": 120, "height": 80}
            )
        if n == 7:
            body += "\n\n|Units|Cost|\n|---|---|" + "\n|35|12|" * 48
        if text and body:
            text += "\n\n"
        ranges.append({"page": n, "start": len(text), "end": len(text) + len(body)})
        text += body
    return {"content": text, "page_ranges": ranges, "images": images}


def legacy_transcripts():
    marker = "\n\n<!-- page-break -->\n\n"
    sheets = [f"## Sheet {n}" for n in range(1, PAGES + 1)]
    for n in (1, 3, 4, PAGES):
        sheets[n - 1] = ""
    sheets[16] += f"\n\n![Stamp 17]({SRC})"
    content = marker.join(sheets).strip()
    legacy = {
        "content": content,
        "page_ranges": [],
        "images": [{"id": 117, "page": 17, "src": SRC, "width": 120, "height": 80}],
    }
    return {
        2: {"content": "Legacy OCR", "images": []},
        3: legacy,
        # A batch join lost its separator. An inline comment cannot replace it.
        4: legacy | {"content": content.replace(marker, "\n\n", 1)},
        5: legacy | {"content": content.replace(marker, " <!-- page-break --> ", 1)},
        # A damaged explicit map must not be silently replaced by guessed ranges.
        6: legacy | {"page_ranges": [{"page": 1, "start": 0, "end": 1}]},
        # A map still identifies all physical sheets when the text is empty.
        7: {
            "content": "",
            "images": [],
            "page_ranges": [
                {"page": n, "start": 0, "end": 0} for n in range(1, PAGES + 1)
            ],
        },
    }


def serve(route):
    url = urlsplit(route.request.url)
    if url.netloc != "loom.test":
        errors.append(url.netloc)
        route.abort()
    elif url.path == "/":
        route.fulfill(path=DIST / "index.html")
    elif url.path.startswith("/assets/"):
        route.fulfill(path=DIST / "assets" / Path(url.path).name)
    elif url.path == "/api/v1/metrics/search":
        route.fulfill(status=204)
    elif (params := document_params(route.request, url)) is not None:
        start, size = params["offset"], params["limit"]
        assert 0 < size <= 100
        offsets.add(start)
        numbers = range(1, TOTAL + 1)
        if "ids" in params:
            numbers = [int(i) for i in params["ids"].split(",") if int(i)]
        if "q" in params:
            query = params["q"].lower()
            numbers = [n for n in numbers if query in document(n)["title"].lower()]
        route.fulfill(
            json={
                "total": len(numbers),
                "documents": [document(n) for n in numbers[start : start + size]],
                "indexed": TOTAL,
                "indexed_chunks": TOTAL,
                "total_chunks": TOTAL,
            }
        )
    elif route.request.method != "GET":
        route.abort()
    elif url.path == "/api/v1/collections":
        route.fulfill(json={"collections": []})
    elif re.fullmatch(r"/api/v1/documents/\d+", url.path):
        number = int(url.path.split("/")[-1])
        doc = document(number)
        route.fulfill(json=doc | (legacy.get(number) or transcript(doc["pages"])))
    elif url.path.endswith("/file"):
        doc = document(int(url.path.split("/")[-2]))
        target = LONG_PAGES // 2 if doc["id"] == LONG_DOC else None
        serve_pdf(
            route,
            doc,
            mixed=True,
            jump=target,
            padding=2 * 1024**2 if target else 0,
            ranges=pdf_ranges if target else None,
        )
    elif re.fullmatch(r"/api/v1/documents/\d+/images/\d+", url.path):
        route.fulfill(
            content_type="image/svg+xml",
            body='<svg xmlns="http://www.w3.org/2000/svg" width="120" height="80"/>',
        )
    elif url.path.endswith("/thumbnail"):
        doc = document(int(url.path.split("/")[-2]))
        check_thumbnail(url, doc)
        number = int(parse_qs(url.query).get("page", ["1"])[0])
        assert 1 <= number <= doc["pages"]
        width, height = (400, 300) if number % 4 == 0 else (300, 400)
        route.fulfill(
            content_type="image/svg+xml",
            body=(
                f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}">'
                f'<text x="20" y="40">Page {number}</text></svg>'
            ),
        )
    else:
        route.abort()


def check_window(page, low, high):
    """Wait for actual, visible documents rather than offscreen placeholders."""
    position = page.wait_for_function(
        """([low, high, total]) => {
          for (const el of document.querySelectorAll('.item[aria-posinset]')) {
            const pos = Number(el.getAttribute('aria-posinset'))
            const rect = el.getBoundingClientRect()
            if (pos >= low && pos <= high && rect.top >= 84 && rect.bottom <= innerHeight
                && Number(el.getAttribute('aria-setsize')) === total
                && el.querySelector('.document strong')?.textContent ===
                  'Catalog ' + String(pos).padStart(4, '0')) return pos
          }
        }""",
        arg=[low, high, TOTAL],
    ).json_value()
    titles = page.locator(".item .document strong").all_text_contents()
    assert 0 < len(titles) == len(set(titles))
    assert page.locator(".item").count() < 80
    return page.locator(f'.item[aria-posinset="{position}"]')


def check_page_layout(reader):
    """Physical pages share one scrollport and each pair shares both edges."""
    assert reader.evaluate(
        """view => {
          const scrolls = el => el.scrollHeight > el.clientHeight + 1
            && ['auto', 'scroll'].includes(getComputedStyle(el).overflowY)
          return scrolls(view) && !Array.from(view.querySelectorAll('*')).some(scrolls)
        }"""
    )
    pairs = reader.evaluate(
        """view => Array.from(view.querySelectorAll('.pdf-page'), sheet => {
          const number = sheet.dataset.page
          const text = view.querySelector('.ocr-page[data-page="' + number + '"]')
          const a = sheet.getBoundingClientRect(), b = text.getBoundingClientRect()
          return [Number(number), a.right - b.left, a.top - b.top, a.bottom - b.bottom]
        })"""
    )
    assert len(pairs) == PAGES
    for n, (number, overlap, top, bottom) in enumerate(pairs, start=1):
        assert number == n and overlap <= 1, (number, overlap)
        assert abs(top) <= 1 and abs(bottom) <= 1, (number, top, bottom)


def painted_width(page, number, previous=0):
    """Wait for the green marker to be painted on a portrait sheet."""
    return page.wait_for_function(
        """([number, previous]) => {
          const canvas = document.querySelector(
            '.pdf-page[data-page="' + number + '"] .pdf-surface canvas')
          if (!canvas || canvas.width <= previous || !canvas.height) return false
          const [r,g,b,a] = canvas.getContext('2d')
            .getImageData(canvas.width * .1, canvas.height * .075, 1, 1).data
          return a > 240 && g > r + 50 && b > r + 20 && canvas.width
        }""",
        arg=[number, previous],
    ).json_value()


def check_render_window(reader, number):
    sheet = reader.locator(f'.pdf-page[data-page="{number}"]')
    expect(sheet.locator(".pdf-surface canvas")).to_be_in_viewport()
    expect(sheet.locator(".textLayer")).to_have_text(f"Selectable sheet {number}")
    # At this desktop size only one or two sheets plus overscan are needed.
    assert 1 <= reader.locator(".pdf-page canvas").count() <= 12
    assert 1 <= reader.locator(".pdf-page .textLayer:has(span)").count() <= 12


def check_long_pdf(page):
    page.locator(f'.item[aria-posinset="{LONG_DOC}"] .document').click()
    reader = page.locator(".reader-pages")
    expect(reader.locator(".pdf-page")).to_have_count(LONG_PAGES)
    first = reader.locator('.pdf-page[data-page="1"]')
    check_render_window(reader, 1)
    assert (
        pdf_ranges and sum(end - start + 1 for start, end in pdf_ranges) < 2 * 1024**2
    )
    heading = first.locator(".textLayer").get_by_text("Selectable sheet 1", exact=True)
    expect(heading).to_be_in_viewport()
    box = heading.bounding_box()
    y = box["y"] + box["height"] / 2
    page.mouse.move(box["x"] + 1, y)
    page.mouse.down()
    page.mouse.move(box["x"] + box["width"] - 1, y, steps=8)
    page.mouse.up()
    assert "sheet" in page.evaluate("window.getSelection().toString()")
    page.evaluate("window.getSelection().removeAllRanges()")

    # Only the HTTPS and in-document destinations are actionable. The PDF
    # also contains javascript:, data: and file: annotations.
    expect(first.locator(".pdf-links a")).to_have_count(2)
    external = first.locator(f'.pdf-links a[href="{EXTERNAL}"]')
    expect(external).to_have_attribute("target", "_blank")
    assert external.evaluate("""a => a.relList.contains('noopener') ||
        a.relList.contains('noreferrer')""")
    internal = first.locator(f'.pdf-links a:not([href="{EXTERNAL}"])')
    assert internal.evaluate("a => !a.href || a.origin === location.origin")
    internal.click()
    middle = LONG_PAGES // 2
    check_render_window(reader, middle)
    expect(page.locator(".pdf-location span")).to_have_text(f"{middle} of {LONG_PAGES}")
    expect(first.locator("canvas, .textLayer span")).to_have_count(0)
    page.get_by_role("button", name=f"Go to page {LONG_PAGES}", exact=True).click()
    check_render_window(reader, LONG_PAGES)
    expect(reader.locator(f'.pdf-page[data-page="{middle}"] canvas')).to_have_count(0)
    page.get_by_label("Close reader").click()


def check_ocr_pages(text):
    expect(text).to_have_count(PAGES)
    expect(text.get_by_text(re.compile(r"^Page \d+$"))).to_have_count(0)
    assert text.evaluate_all("pages => pages.map(p => p.getAttribute('aria-label'))") == [
        f"OCR page {n}" for n in range(1, PAGES + 1)
    ]


def check_reader(page):
    reader = page.locator(".reader-pages")
    text = reader.locator(".ocr-page")
    sidebar = page.get_by_label("Page thumbnails", exact=True)
    expect(sidebar).to_be_visible()
    expect(reader).to_be_visible()
    expect(page.locator(".reader .switch")).to_have_count(0)
    check_ocr_pages(text)
    expect(text.nth(2)).to_contain_text("No text on this page.")
    expect(text.nth(3).locator("h2")).to_have_text("Receipt 4")
    expect(text.last).to_contain_text("🧾 Cafe\u0301 · 京都")
    expect(text.locator("tbody tr")).to_have_count(48)
    for n in (1, 17):
        expect(text.get_by_alt_text(f"Stamp {n}", exact=True)).to_have_attribute(
            "src", re.compile(rf"^/api/v1/documents/\d+/images/{100 + n}$")
        )
    for label in ("Previous page", "Next page"):
        expect(page.get_by_label(label)).to_have_count(0)

    def current(number):
        thumb = sidebar.get_by_role("button", name=f"Go to page {number}", exact=True)
        expect(thumb).to_have_attribute("aria-current", "page")
        expect(thumb).to_be_in_viewport()
        expect(reader.locator(f'.pdf-page[data-page="{number}"]')).to_be_in_viewport()
        expect(text.nth(number - 1)).to_be_in_viewport()

    current(1)
    # Scroll over a page boundary on the original, then back on the OCR side.
    first = reader.locator('.pdf-page[data-page="1"]')
    check_render_window(reader, 1)
    expect(reader.locator(f'.pdf-page[data-page="{PAGES}"] canvas')).to_have_count(0)
    check_page_layout(reader)
    first.hover()
    distance = round(first.bounding_box()["height"])
    page.mouse.wheel(0, distance)
    current(2)
    assert reader.evaluate("el => el.scrollTop") > 0
    text.nth(1).hover()
    page.mouse.wheel(0, -distance)
    current(1)
    # The last row of a very tall table must still belong to sheet 7.
    last_row = text.nth(6).locator("tbody tr").last
    last_row.evaluate("el => el.scrollIntoView({block: 'center'})")
    expect(last_row).to_be_in_viewport()
    current(7)
    # Wait for the following landscape sheet to replace the portrait placeholder.
    page.wait_for_function("""() => {
        const sheet = document.querySelector('.pdf-page[data-page="8"] .paper')
        return sheet.querySelector('canvas') && sheet.clientWidth > sheet.clientHeight
    }""")
    check_page_layout(reader)

    # Jump well beyond the initially visible pages, past several landscape sheets.
    sidebar.get_by_role("button", name="Go to page 17", exact=True).click()
    current(17)
    # With a magnified scan, pan to either edge without moving the text.
    initial_width = painted_width(page, 17)
    fixed = text.nth(16).bounding_box()["x"]
    page.get_by_label("Zoom in").click()
    current(17)
    # The same sheet must gain raster detail as the user zooms in.
    painted_width(page, 17, initial_width)
    page.wait_for_function("""() => {
        const area = document.querySelector('.reader-pages')
        return area.scrollLeft > 0 && area.scrollLeft + area.clientWidth < area.scrollWidth
    }""")
    reader.evaluate("el => el.scrollLeft = 0")
    assert abs(text.nth(16).bounding_box()["x"] - fixed) < 1
    assert text.nth(16).evaluate("""el => {
        const box = el.getBoundingClientRect()
        return el.contains(document.elementFromPoint(box.x + 4, box.y + 4))
    }""")
    reader.evaluate("el => el.scrollLeft = el.scrollWidth")
    assert abs(text.nth(16).bounding_box()["x"] - fixed) < 1
    check_page_layout(reader)
    page.get_by_label("Zoom out").click()
    current(17)
    page.get_by_label("Hide thumbnails").click()
    expect(sidebar).to_be_hidden()
    expect(reader.locator('.pdf-page[data-page="17"]')).to_be_in_viewport()
    page.get_by_label("Show thumbnails").click()
    current(17)
    expect(first.locator("canvas, .textLayer span")).to_have_count(0)
    page.get_by_label("Zoom in").click()
    reader.evaluate("el => el.scrollTop = el.scrollHeight")
    current(PAGES)
    check_render_window(reader, PAGES)


def check_resize(page):
    reader = page.locator(".reader-pages")
    page.get_by_role("button", name="Go to page 17", exact=True).click()
    expect(reader.locator('.ocr-page[data-page="17"]')).to_be_in_viewport()
    page.set_viewport_size({"width": 1024, "height": 800})
    expect(reader.locator(".ocr-page:visible")).to_have_count(0)
    page.get_by_role("button", name="OCR text", exact=True).click()
    expect(reader.locator(".pdf-page:visible")).to_have_count(0)
    expect(reader.locator('.ocr-page[data-page="17"]')).to_be_in_viewport()
    # The OCR pane can change the active page while the original is hidden.
    reader.locator('.ocr-page[data-page="10"]').evaluate(
        "el => el.scrollIntoView({block: 'center'})"
    )
    active = page.locator('.pdf-thumbnails [aria-current="page"]')
    expect(active).to_have_text("10")
    page.get_by_role("button", name="Original", exact=True).click()
    expect(reader.locator('.pdf-page[data-page="10"]')).to_be_in_viewport()
    page.set_viewport_size({"width": 1280, "height": 900})
    expect(reader.locator('.pdf-page[data-page="10"]')).to_be_in_viewport()
    expect(reader.locator('.ocr-page[data-page="10"]')).to_be_in_viewport()
    expect(active).to_have_text("10")
    check_page_layout(reader)


def check_legacy(page):
    reader = page.locator(".reader-pages")
    text = reader.locator(".ocr-page")
    close = page.get_by_label("Close reader")

    def open_document(number):
        page.locator(f'.item[aria-posinset="{number}"] .document').click()

    open_document(2)
    expect(reader.locator(".pdf-page").first).to_be_visible()
    expect(text).to_have_text("Legacy OCR")
    expect(text).to_have_count(1)
    close.click()

    open_document(3)
    check_ocr_pages(text)
    for n in (1, 3, 4, PAGES):
        expect(text.nth(n - 1)).to_contain_text("No text on this page.")
    expect(text.nth(4).locator("h2")).to_have_text("Sheet 5")
    expect(text.nth(16).get_by_alt_text("Stamp 17")).to_have_attribute(
        "src", "/api/v1/documents/3/images/117"
    )
    check_page_layout(reader)
    close.click()

    for number in (4, 5, 6):
        open_document(number)
        expect(text).to_contain_text(re.compile(r"\bSheet 2\b"))
        expect(text).to_contain_text(f"Sheet {PAGES - 1}")
        expect(text).to_have_count(1)
        close.click()

    open_document(7)
    expect(text.locator(".ocr-placeholder")).to_have_text(
        ["No text on this page."] * PAGES
    )
    check_page_layout(reader)
    close.click()


offsets = set()
pdf_ranges = []
errors = []
legacy = legacy_transcripts()
with sync_playwright() as w:
    browser = w.chromium.launch(channel="chrome")
    page = browser.new_page(
        viewport={"width": 1280, "height": 900}, service_workers="block"
    )
    page.context.route("**/*", serve)
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.goto("http://loom.test/")
    check_window(page, 1, 1)
    for label in ("Previous results", "Next results"):
        expect(page.get_by_label(label)).to_have_count(0)

    for layout in ("grid", "list"):
        page.get_by_label(layout.capitalize() + " view").click()
        page.locator(f".{layout} .document").first.wait_for()
        page.evaluate("window.scrollTo(0, document.documentElement.scrollHeight / 2)")
        card = check_window(page, 530, 680)
        before = page.evaluate("window.scrollY")
        card.locator(".document").click()
        check_reader(page)
        page.get_by_label("Close reader").click()
        expect(card).to_be_in_viewport()
        assert abs(page.evaluate("window.scrollY") - before) < 5

        page.evaluate("window.scrollTo(0, document.documentElement.scrollHeight)")
        check_window(page, TOTAL, TOTAL)
        page.get_by_label("Search documents").fill("Catalog 0721")
        expect(page.locator(".item .document strong")).to_have_text(["Catalog 0721"])
        assert page.evaluate("window.scrollY") == 0
        page.get_by_label("Clear search").click()
        check_window(page, 1, 1)

    page.get_by_label("Add to starred").first.click()
    page.locator("nav").get_by_role("button", name=re.compile("^Starred")).click()
    expect(page.locator(".item .document strong")).to_have_count(1)
    page.get_by_label("Remove from starred").click()
    expect(page.get_by_text("Star documents to find them here.")).to_be_visible()
    page.get_by_text("View all documents").click()
    page.get_by_label("Grid view").click()
    check_window(page, 1, 1)
    page.locator(".document").first.click()
    check_resize(page)
    page.get_by_label("Close reader").click()
    check_legacy(page)
    check_long_pdf(page)
    page.set_viewport_size({"width": 390, "height": 844})
    page.wait_for_function("document.querySelector('.item').offsetWidth > 320")
    page.evaluate("window.scrollTo(0, document.documentElement.scrollHeight)")
    card = check_window(page, TOTAL, TOTAL)
    card.locator(".document").click()
    page.get_by_label("Show thumbnails").click()
    sidebar = page.get_by_label("Page thumbnails", exact=True)
    expect(sidebar).to_be_visible()
    page.keyboard.press("Escape")
    expect(sidebar).to_be_hidden()
    expect(page.locator(".reader-pages .pdf-page").first).to_be_visible()
    page.get_by_label("Show thumbnails").click()
    page.get_by_role("button", name="Go to page 9", exact=True).click()
    expect(page.get_by_label("Page thumbnails", exact=True)).to_be_hidden()
    expect(page.locator('.pdf-page[data-page="9"]')).to_be_in_viewport()
    page.get_by_role("button", name="OCR text", exact=True).click()
    expect(page.locator('.ocr-page[data-page="9"]')).to_be_in_viewport()
    page.get_by_role("button", name="Original", exact=True).click()

    # At low zoom, both final sheets can be visible at the bottom.
    for _ in range(2):
        page.get_by_label("Zoom out").click()
    for number in (PAGES, PAGES - 1):
        page.get_by_label("Show thumbnails").click()
        sidebar.get_by_role("button", name=f"Go to page {number}", exact=True).click()
        expect(sidebar).to_be_hidden()
        expect(page.locator(".pdf-location span")).to_have_text(f"{number} of {PAGES}")
        expect(page.locator(f'.pdf-page[data-page="{number}"]')).to_be_in_viewport()
    page.get_by_label("Close reader").click()
    expect(card).to_be_in_viewport()
    assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")
    assert min(offsets) == 0 and max(offsets) >= TOTAL - 100
    assert not errors, errors
    browser.close()
    print(
        "Virtual grid, list, shared PDF and OCR scroll, legacy OCR, search, stars and mobile passed"
    )
