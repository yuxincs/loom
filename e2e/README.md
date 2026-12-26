# Writing Loom scenarios

See the [run commands and prerequisites](../README.md#verification).
`cargo e2e` uses [one Rust runner](main.rs). Each client has a disposable
library, so a collection created in one client cannot satisfy an assertion
in another. Steps within each scenario execute in order.

## Add a shared workflow

Append a named scenario to [scenarios.json](scenarios.json). For example,
a workflow that opens the second page of the ledger and checks its OCR can
use existing actions without changing any driver.

```json
{
  "name": "Read the second ledger page",
  "steps": [
    {"action": "open", "document": "ledger"},
    {"action": "page", "number": 2},
    {"action": "read", "text": "Planting tray"}
  ]
}
```

Use document names from [the corpus](corpus.rs). The runner replaces
assumptions about numeric IDs with a name-to-ID map from that client's upload
responses. Page numbers start at one. Each scenario should leave the original
documents intact. Use `deleteCreated` for uploaded or merged copies and
`deleteCollection` for temporary collections.

If an action is missing, add it to [the Rust plan](plan.rs), the
[HTTP driver](http/scenarios.rs), the [web step types](web/harness.ts) and
[Playwright driver](web/scenarios.spec.ts), and the
[XCUITest driver](ios/LoomUITests.swift). Unknown actions fail the run.
Keep browser selectors, native accessibility identifiers and HTTP requests
out of the shared scenario file.

## Add focused coverage

Keep checks specific to a client in its directory. Examples include
[restart recovery](http/recovery.rs), [PDF range caching](web/cache.spec.ts)
and [device login](ios/LoomUITests.swift). Browser specs import `test` from
[fixtures.ts](web/fixtures.ts) to check page errors and search requests.
Use its `library` fixture for extra uploads and controlled processing delays.

Use only fictional files in [testdata/](testdata/). Each upload has a
same-stem Markdown transcript. Register layout, page and image data in
[corpus.rs](corpus.rs). Review the exact binary and update the allowlist in
[.gitignore](../.gitignore) and the pinned SHA-256 in
[the privacy check](../script/check-privacy.mjs) when changing a fixture.
The harness runs offline with deterministic provider responses. It checks
application behavior, while model quality is evaluated separately.
