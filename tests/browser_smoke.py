import io
import os
import sqlite3
import subprocess
import tempfile
from pathlib import Path

from PIL import Image, ImageDraw, ImageFont
from playwright.sync_api import sync_playwright

buf = io.BytesIO()
im = Image.new("RGB", (1100, 480), "white")
draw = ImageDraw.Draw(im)
for i, t in enumerate(
    [
        "Loom Observatory Report",
        "Annual telescope inspection",
        "Testing automatic document processing",
    ]
):
    draw.text(
        (40, 40 + i * 125),
        t,
        font=ImageFont.truetype(
            "/System/Library/Fonts/Helvetica.ttc", 60 if not i else 36
        ),
        fill="black",
    )
im.save(buf, format="PNG")
url = "http://127.0.0.1:8022"
with tempfile.TemporaryDirectory() as tmp, sync_playwright() as w:
    server = subprocess.Popen(
        ["backend/target/debug/loom"],
        env=dict(os.environ, LOOM_DATA=tmp, LOOM_BIND="127.0.0.1:8022"),
    )
    try:
        b = w.chromium.launch(channel="chrome")
        p = b.new_page()
        p.set_default_timeout(10000)
        p.on("pageerror", lambda err: print(str(err)[:100]))
        assert server.poll() is None
        p.goto(url)
        p.get_by_role("button", name="Upload document").click()
        p.locator("input[type=file]").set_input_files(
            {"name": "report.png", "mimeType": "image/png", "buffer": buf.getvalue()}
        )
        p.locator("button[type=submit]").click()
        p.locator(".paper img").wait_for()
        p.get_by_text("OCR text", exact=True).click()
        p.locator("article").get_by_text("telescope", exact=False).first.wait_for(
            timeout=60000
        )
        assert "Observatory" in p.locator("dialog .title h2").inner_text()
        with p.expect_download() as download:
            p.get_by_label("Download original").click()
        assert download.value.path().read_bytes() == buf.getvalue()
        print("download matches")
        p.keyboard.press("Escape")
        p.get_by_label("Search documents").fill("telescope")
        p.locator("mark").first.wait_for()
        assert p.get_by_label("Semantic search").count() == 0
        p.wait_for_function("""async () => {
          const {metrics} = await fetch('/api/v1/metrics').then(r => r.json())
          return ['ocr','metadata','embedding','search'].every(
            name => metrics.some(m => m.name===name && m.count>0 && m.p50>=0))
        }""")
        print("OCR, title, embedding and search timings recorded")
        assert p.locator(".item").count() == 1
        with sqlite3.connect(Path(tmp) / "loom.sqlite") as db:
            assert db.execute("SELECT count(*) FROM document_chunks").fetchone() == (1,)
            original = Path(db.execute("SELECT path FROM documents").fetchone()[0])
            p.locator(".document").click()
            remove = p.get_by_role("button", name="Delete document", exact=True)
            remove.click()
            p.get_by_role("button", name="Cancel", exact=True).click()
            remove.click()
            with p.expect_response(lambda r: r.request.method == "DELETE") as deleted:
                p.get_by_role("button", name="Delete", exact=True).click()
            assert deleted.value.status == 204
            assert db.execute("SELECT count(*) FROM documents").fetchone() == (0,)
            assert db.execute("SELECT count(*) FROM document_chunks").fetchone() == (0,)
            assert not original.exists()
        for suffix in ["/docs/", "/docs/?service=ai"]:
            p.goto(url + suffix)
            p.locator(".opblock").first.wait_for()
            public = p.locator('.opblock [data-path^="/api/v1/"]')
            assert public.count() == p.locator(".opblock").count()
            print("operations", p.locator(".opblock").count())
        assert p.request.get(url + "/docs/ai.json").status == 404
        b.close()
    finally:
        server.terminate()
        server.wait()
