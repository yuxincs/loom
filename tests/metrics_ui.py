"""Exercise browser latency samples and the metrics dialog with synthetic API data."""

import math
import sys
from urllib.parse import urlsplit

from document_requests import document_params
from playwright.sync_api import expect, sync_playwright

url = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8020/"
durations = []
searches = []
held = []
refreshes = []
errors = []


def metrics():
    rows = []
    for name, count, samples in [
        ("ocr", 972, [12750, 21000, 24035, 89000, 1800000]),
        ("metadata", 972, [0.001, 0.0015, 0.0017, 0.0019, 0.0023]),
        ("embedding", 10000, [326, 345, 402, 510, 603]),
        ("rerank", 0, [None] * 5),
        ("search", len(durations), [340, 411, 443, 527, 683]),
    ]:
        row = dict(zip(("p25", "p50", "p75", "p90", "p99"), samples, strict=True))
        rows.append(dict(name=name, count=count, **row))
    return {
        "metrics": rows,
        "unit": "ms",
        "refresh": {"total": 972, "applied": 230, "staged": 2, "failed": 1},
        "pending_chunks": 218,
    }


def serve(route):
    req = route.request
    location = urlsplit(req.url)
    if req.method == "POST" and location.path == "/api/v1/metrics/search":
        assert not location.query and set(req.post_data_json) == {"duration_ms"}
        duration = req.post_data_json["duration_ms"]
        # A 220 ms debounce precedes both cached and uncached results.
        assert math.isfinite(duration) and 205 <= duration < 10000
        durations.append(duration)
        route.fulfill(status=204)
    elif req.method == "GET" and location.path == "/api/v1/metrics":
        refreshes.append(1)
        route.fulfill(json=metrics())
    elif req.method == "GET" and location.path == "/api/v1/collections":
        route.fulfill(json={"collections": []})
    elif (params := document_params(req, location)) is not None:
        q = params.get("q", "")
        if q:
            assert params["semantic"] is True and params["sort"] == "relevance"
        offset, limit = params["offset"], params["limit"]
        searches.append((q, offset))
        if q == "stale":
            held.append(route)
            return
        if q == "broken":
            route.fulfill(status=503, json={"detail": "Unavailable"})
            return
        total = 0 if q == "empty" else 234
        docs = [
            {
                "id": n,
                "title": f"{q} record {n}",
                "status": "ready",
                "collection_ids": [],
                "original": False,
            }
            for n in range(offset, min(total, offset + limit))
        ]
        route.fulfill(
            json={
                "total": total,
                "documents": docs,
                "indexed": total,
                "indexed_chunks": total,
                "total_chunks": total,
            }
        )
    else:
        route.abort()


with sync_playwright() as w:
    browser = w.chromium.launch(channel="chrome")
    page = browser.new_page(
        viewport={"width": 1280, "height": 900}, service_workers="block"
    )
    page.set_default_timeout(5000)
    page.route("**/api/**", serve)
    page.on("pageerror", lambda err: errors.append(str(err)))
    page.goto(url)
    page.locator(".document").first.wait_for()
    search = page.get_by_label("Search documents")
    expect(page.get_by_label("Semantic search")).to_have_count(0)
    assert not durations
    search.fill("background")
    page.evaluate('document.dispatchEvent(new Event("visibilitychange"))')
    expect(page.locator(".document").first).to_contain_text("background")
    with page.expect_response("**/api/v1/metrics/search"):
        search.fill("invoice")
    assert len(durations) == 1
    expect(page.locator(".document").first).to_contain_text("invoice")
    page.evaluate("scrollTo(0, document.documentElement.scrollHeight)")
    page.locator('.item[aria-posinset="234"]').wait_for()
    page.get_by_label("List view").click()
    search.fill("broken")
    expect(page.get_by_role("alert")).to_contain_text("Unavailable")
    assert len(durations) == 1
    with page.expect_request("**/api/v1/documents/search") as stale:
        search.fill("  stale  ")
    assert stale.value.post_data_json["q"] == "stale"
    with page.expect_response("**/api/v1/metrics/search"):
        search.fill("empty")
        held[0].fulfill(json={"total": 0, "documents": []})
    expect(page.get_by_text("No documents found.")).to_be_visible()
    assert len(durations) == 2
    with page.expect_response("**/api/v1/metrics/search"):
        search.fill("invoice")
    assert len(durations) == 3 and searches.count(("invoice", 0)) == 1
    expect(page.locator(".indexed")).to_have_count(0)

    button = page.get_by_role("button", name="Development metrics")
    button.click()
    dialog = page.get_by_role("dialog", name="Development metrics")
    expect(dialog.locator("tbody tr")).to_have_count(5)
    expect(dialog.get_by_role("progressbar")).to_have_attribute("value", "232")
    expect(dialog.get_by_text("0.0015", exact=True)).to_be_visible()
    assert dialog.evaluate(
        "(node) => node.clientHeight <= node.firstElementChild.clientHeight + 2"
    )
    expect(dialog.locator("thead th")).to_have_text(
        ["Operation", "Samples", "P25", "P50", "P75", "P90", "P99"]
    )
    expect(dialog.locator("tbody tr").nth(3).locator("td")).to_have_text(
        ["0", "—", "—", "—", "—", "—"]
    )
    expect(dialog.locator("tbody tr").nth(4).locator("td")).to_have_text(
        ["3", "340", "411", "443", "527", "683"]
    )
    with page.expect_response("**/api/v1/metrics"):
        page.get_by_label("Refresh metrics").click()
    assert len(refreshes) == 2
    page.keyboard.press("Escape")
    expect(dialog).to_have_count(0)
    expect(search).to_have_value("invoice")
    page.set_viewport_size({"width": 360, "height": 740})
    page.get_by_label("Open navigation").click()
    button.click()
    expect(dialog.locator("tbody tr")).to_have_count(5)
    expect(dialog.get_by_role("progressbar")).to_have_attribute("value", "232")
    expect(dialog.get_by_text("0.0015", exact=True)).to_be_visible()
    assert dialog.evaluate(
        "(node) => node.clientHeight <= node.firstElementChild.clientHeight + 2"
    )
    assert dialog.evaluate("(node) => node.scrollWidth <= node.clientWidth")
    assert dialog.locator("td").evaluate_all(
        "(cells) => cells.every(c => c.scrollWidth <= c.clientWidth)"
    )
    page.get_by_label("Close metrics").click()
    assert len(durations) == 3 and not errors, errors
    browser.close()
print("Search telemetry and desktop/mobile metrics passed")
