"""Exercise the React upload form with all HTTP traffic intercepted in Chrome."""

import re
import sys
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

ROOT = Path(__file__).resolve().parents[1]
DIST = Path(sys.argv[1]) if len(sys.argv) > 1 else ROOT / "frontend/dist"
FIXTURES = ROOT / "backend/tests/backend/fixtures"
DOC = {
    "id": 5,
    "title": "March bill",
    "status": "ready",
    "date": "2026-03-01",
    "mime": "application/pdf",
    "original": False,
    "collection_ids": [],
    "content": "Invoice",
    "images": [],
}
keys = []


def serve(route):
    req = route.request
    url = urlsplit(req.url)
    if url.hostname != "localhost":
        return route.abort()
    if url.path == "/":
        return route.fulfill(path=DIST / "index.html")
    if url.path.startswith("/assets/"):
        return route.fulfill(path=DIST / "assets" / Path(url.path).name)
    if req.method == "GET" and url.path == "/api/v1/collections":
        return route.fulfill(json={"collections": []})
    if req.method == "GET" and url.path == "/api/v1/documents":
        return route.fulfill(json={"documents": [], "total": 0})
    if req.method == "GET" and url.path == "/api/v1/documents/5":
        return route.fulfill(json=DOC)
    if req.method == "POST" and url.path == "/api/v1/documents":
        assert not url.query and "authorization" not in req.headers
        assert req.headers["content-type"].startswith("multipart/form-data; boundary=")
        key = req.headers["idempotency-key"]
        assert re.fullmatch(r"[A-Za-z0-9._~-]{1,128}", key)
        keys.append(key)
        if len(keys) < 5:
            return route.abort("connectionreset")
        return route.fulfill(status=200, headers={"Idempotency-Replayed": "true"}, json=DOC)
    route.abort()


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(channel="chrome")
    page = browser.new_page(service_workers="block")
    page.set_default_timeout(5000)
    page.route("**/*", serve)
    page.goto("http://localhost/")
    page.get_by_role("button", name="Upload document").click()
    dialog = page.get_by_role("dialog", name="Upload document")
    picker = dialog.get_by_label("Document file")
    title = dialog.get_by_placeholder("Suggest a title automatically")
    submit = dialog.get_by_role("button", name="Upload", exact=True)

    def interrupted():
        with page.expect_request("**/api/v1/documents"):
            submit.click()
        expect(dialog.get_by_role("alert")).to_be_visible()
        expect(submit).to_be_enabled()

    picker.set_input_files(FIXTURES / "bicycle.pdf")
    title.fill("Receipt")
    interrupted()
    title.fill(" Receipt ")
    interrupted()
    title.fill("March bill")
    interrupted()
    picker.set_input_files(FIXTURES / "march.pdf")
    interrupted()
    submit.click()
    expect(page.get_by_role("dialog", name="Document reader")).to_be_visible()
    assert len(keys) == 5
    assert keys[0] == keys[1] and keys[3] == keys[4]
    assert len(set(keys)) == 3
    browser.close()
    print("Upload retries, changed file and title, and successful replay passed")
