"""Exercise the Markdown reader with synthetic data and no live API calls."""

import base64
from pathlib import Path
from urllib.parse import urlsplit

from document_requests import document_params
from pdf_fixture import check_thumbnail, serve_pdf
from playwright.sync_api import expect, sync_playwright

ORIGIN = "http://loom.test"
DIST = Path(__file__).resolve().parents[1] / "frontend" / "dist"
PNG = "iVBORw0KGgoAAAANSUhEUgAAAAMAAAACCAIAAAASFvFNAAAAEElEQVR4nGP4b7wKghjgLABxogspfQoBgQAAAABJRU5ErkJggg=="
SRC = "imgs/input_page_001/000_img_in_image_box_0_0_900_600.png"
TABLE = "imgs/input_page_001/001_img_in_seal_box_0_0_3_2.png"
IMAGES = []
loaded = []
CONTENT = """
# Project report

**C++** project notes. This long paragraph must remain readable on narrow
screens, even if the library cards only show two lines of their own text.
The remainder should wrap and never disappear below an ellipsis.

- [x] Completed
- [ ] Still open

| Project | Amount |
| --- | ---: |
| C++ | 12 |

<table style="position:fixed;inset:0" class="reader">
<tr><th colspan="6">Annual costs</th></tr>
<tr><td>Q1</td><td>Q2</td><td>Q3</td><td>Q4</td><td>Year</td><td>C++</td></tr>
</table>

~~~html
<script>literal code</script>
~~~

[Readable label](javascript:alert%281%29)

![Image description](https://example.invalid/beacon)
![Other document](/api/v1/documents/2/images/1)
![Dangerous image](data:image/svg+xml;base64,PHN2Zz4=)
![Local file](file:///tmp/beacon.png)
![No protocol](//example.invalid/beacon)
<img src="javascript:alert(1)" srcset="/beacon 1x" onload="window.untrusted = true">

<style>body{display:none}</style>
<script>window.untrusted = true</script>
<iframe src="https://example.invalid/beacon"></iframe>
<img src="/beacon" onerror="window.untrusted = true">
<form><input type="text"><button>Submit</button></form>
"""
DOC = {
    "id": 1,
    "revision": "report-v1",
    "title": "C++ report",
    "collection_ids": [],
    "date": "2026-01-02",
    "original": True,
    "mime": "application/pdf",
    "pages": 1,
    "status": "ready",
    "snippet": "",
}
unexpected = []


def serve(route):
    url = urlsplit(route.request.url)
    if url.netloc != "loom.test" or url.path == "/beacon":
        unexpected.append(url.path)
        route.abort()
    elif url.path == "/":
        route.fulfill(path=DIST / "index.html")
    elif url.path.startswith("/assets/"):
        route.fulfill(path=DIST / "assets" / Path(url.path).name)
    elif url.path == "/api/v1/collections":
        route.fulfill(json={"collections": []})
    elif document_params(route.request, url) is not None:
        route.fulfill(json={"total": 1, "documents": [DOC]})
    elif url.path == "/api/v1/documents/1":
        route.fulfill(json={**DOC, "content": CONTENT, "images": IMAGES})
    elif url.path == "/api/v1/documents/1/file":
        serve_pdf(route, DOC)
    elif url.path.startswith("/api/v1/documents/1/images/"):
        asset = int(url.path.split("/")[-1])
        loaded.append(asset)
        if asset == 34:
            route.fulfill(status=404)
        else:
            route.fulfill(content_type="image/png", body=base64.b64decode(PNG))
    elif url.path.endswith("/thumbnail"):
        check_thumbnail(url, DOC)
        route.fulfill(
            content_type="image/svg+xml",
            body='<svg xmlns="http://www.w3.org/2000/svg"/>',
        )
    elif url.path.startswith("/api/"):
        if route.request.resource_type == "image":
            unexpected.append(url.path)
        route.fulfill(status=204)
    else:
        route.abort()


with sync_playwright() as w:
    browser = w.chromium.launch(channel="chrome")
    page = browser.new_page(
        viewport={"width": 390, "height": 844}, service_workers="block"
    )
    page.context.route("**/*", serve)
    page.on("pageerror", lambda error: unexpected.append(str(error)))
    page.goto(ORIGIN)
    page.get_by_label("Search documents").fill("C++")
    page.locator(".item strong mark").wait_for()
    page.locator(".document").click()
    page.get_by_role("button", name="OCR text", exact=True).click()
    reader = page.locator("article .ocr-markdown")
    expect(reader.locator("h1")).to_have_text("Project report")
    expect(reader.locator("strong")).to_have_css("display", "inline")
    expect(reader.locator("p").first).to_have_css("overflow", "visible")
    expect(reader.locator("li")).to_have_text(["☑ Completed", "☐ Still open"])
    expect(reader.locator("mark")).to_have_text(["C++"] * 3)
    expect(reader.locator("table")).to_have_count(2)
    expect(reader.locator("thead th").last).to_have_css("text-align", "right")
    expect(reader.locator("th[colspan='6']")).to_have_text("Annual costs")
    expect(reader.locator("pre code")).to_have_text("<script>literal code</script>")
    expect(reader).to_contain_text("Readable label")
    expect(reader).to_contain_text("Image description")
    expect(
        reader.locator(
            "script,style,iframe,img,input,form,button,a,[src],[href],.reader"
        )
    ).to_have_count(0)
    expect(reader.locator("table").last).to_have_css("position", "static")
    assert reader.locator(".ocr-table").last.evaluate(
        "el => el.scrollWidth > el.clientWidth"
    )
    assert reader.evaluate("el => el.scrollWidth <= el.clientWidth")
    page.get_by_role("button", name="Close reader").click()
    CONTENT = "![image](crops/001.jpg)\n\n![](https://example.invalid/beacon)"
    page.locator(".document").click()
    page.get_by_role("button", name="OCR text", exact=True).click()
    expect(reader).to_have_text("No OCR text available.")
    expect(reader.locator("img")).to_have_count(0)
    page.get_by_role("button", name="Close reader").click()
    IMAGES = [
        {"id": 31, "src": SRC, "width": 900, "height": 600},
        {"id": 32, "src": TABLE, "width": 3, "height": 2},
        {"id": 33, "src": SRC, "width": 3, "height": 2},
        {"id": 34, "src": "imgs/missing.png", "width": 3, "height": 2},
    ]
    CONTENT = f"""![Figure one]({SRC})

<table><tr><td><img src="{TABLE}" alt="Seal" style="position:fixed"
 srcset="/beacon 2x" onload="window.untrusted = true"></td></tr></table>

![Figure two]({SRC})

![Embedded](data:image/png;base64,{PNG})

![Missing figure](imgs/missing.png)
"""
    page.locator(".document").click()
    page.get_by_role("button", name="OCR text", exact=True).click()
    expect(reader).to_contain_text("Missing figure")
    expect(reader.locator("img")).to_have_count(4)
    expect(reader.locator("table img")).to_have_attribute("alt", "Seal")
    expect(reader.locator("img[style],img[onload],img[srcset]")).to_have_count(0)
    expect(reader.get_by_alt_text("Figure one")).to_have_attribute(
        "src", "/api/v1/documents/1/images/31"
    )
    expect(reader.get_by_alt_text("Figure two")).to_have_attribute(
        "src", "/api/v1/documents/1/images/33"
    )
    page.wait_for_function("""() => Array.from(document.querySelectorAll(
       'article .ocr-markdown img')).every(img => img.naturalWidth === 3
        && img.naturalHeight === 2 && img.loading === 'lazy')""")
    assert sorted(loaded) == [31, 32, 33, 34]
    assert reader.evaluate("el => el.scrollWidth <= el.clientWidth")
    assert reader.get_by_alt_text("Figure one").evaluate(
        "el => el.width < 390 && Math.abs(el.width / el.height - 1.5) < 0.02"
    )
    page.get_by_role("button", name="Close reader").click()
    CONTENT = f"![image]({SRC})"
    page.locator(".document").click()
    page.get_by_role("button", name="OCR text", exact=True).click()
    expect(reader.locator("img")).to_be_visible()
    expect(reader).to_have_text("")
    page.get_by_role("button", name="Close reader").click()
    CONTENT = (
        f"~~~text\n![image]({SRC})\n~~~\n\n~~~json\nunfinished\n\n![image]({SRC})\n"
    )
    page.locator(".document").click()
    page.get_by_role("button", name="OCR text", exact=True).click()
    expect(reader.locator("pre code")).to_have_text([f"![image]({SRC})", "unfinished"])
    expect(reader.locator("img")).to_have_count(1)
    expect(reader.locator("img")).to_have_attribute("src", "/api/v1/documents/1/images/31")
    # A wide reader shows a single-page PDF and its text together. Other
    # file types continue to use the switch regardless of window size.
    page.set_viewport_size({"width": 1100, "height": 768})
    expect(page.get_by_role("region", name="PDF pages")).to_be_visible()
    expect(page.locator(".pdf-page .textLayer")).to_have_text("Selectable sheet 1")
    expect(reader).to_be_visible()
    expect(page.locator(".reader .switch")).to_have_count(0)
    page.get_by_label("Close reader").click()
    DOC["mime"] = "image/png"
    page.locator(".document").click()
    expect(page.locator(".reader .paper img")).to_be_visible()
    page.get_by_role("button", name="OCR text", exact=True).click()
    expect(reader).to_be_visible()
    expect(page.locator(".reader .paper img")).to_have_count(0)
    assert not page.evaluate("window.untrusted")
    assert not unexpected, unexpected
    browser.close()
    print(
        "Markdown, GFM, mobile tables, inline images, highlighting and content isolation passed"
    )
