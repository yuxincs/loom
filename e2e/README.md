# Writing Loom scenarios

Add one JSON file to [scenarios/](scenarios/) for each user journey. The
[Rust runner](runner/scenarios.rs) sends each `input` to the selected
clients and compares their observations with the same `output`. A journey
using existing actions needs no new code or registration.

## Add a scenario

Use a short filename with lowercase letters, numbers and hyphens. The
filename without `.json` is the ID used by the CLI and the report. This
is [find-hotel.json](scenarios/find-hotel.json).

```json
{
  "name": "Find a hotel receipt by city",
  "steps": [
    {
      "input": {"action": "search", "query": "Lisbon"},
      "output": {"document": "hotel", "textContains": "Lisbon"}
    },
    {
      "input": {"action": "open", "document": "hotel"},
      "output": {"document": "hotel", "title": "Northwind Hotel Receipt"}
    },
    {
      "input": {"action": "read"},
      "output": {"textContains": "Guest room 204"}
    }
  ]
}
```

For an example that starts with an upload, see
[receipt-round-trip.json](scenarios/receipt-round-trip.json). It uploads the
same receipt with a different title, checks that Loom kept the original,
then searches for it and verifies its OCR.

The [plan loader](runner/plan.rs) validates **every** file before starting any
client, even on a focused run. Exactly one file declares `"setup": true`.
Setup runs first. The remaining files run in order by ID.

## Upload the fixtures

Each target starts with an empty library. The five [setup steps](scenarios/upload-library.json)
upload the [synthetic files](testdata/) through that client. For example,
this step imports the hotel receipt.

```json
{
  "input": {"action": "upload", "file": "hotel.jpg"},
  "output": {"document": "hotel", "title": "Northwind Hotel Receipt", "duplicate": false}
}
```

Omit `title` in the input to exercise automatic title generation. The
runner binds each fixture name to the actual ID returned on that target.
It verifies original bytes, OCR and complete indexing before the first
ordinary journey. Setup has its own row in the report.

## Run the suite

Use the [setup instructions](../README.md#verification) and run from the
repository root.

| Command | What runs |
| --- | --- |
| `cargo e2e --list` | Validate and list the scenarios without starting any clients |
| `cargo e2e --scenario upload-library` | Just the upload steps on all clients |
| `cargo e2e --scenario find-hotel` | Upload setup followed by the hotel scenario on all clients |
| `cargo e2e --scenario find-hotel --scenario file-receipt --http --web` | Two scenarios on HTTP and Chrome |
| `cargo e2e --scenarios-only` | Every shared scenario on all clients |
| `cargo e2e` | All shared scenarios and the additional platform and protocol checks |

Use `--http`, `--web` and `--ios` in any combination. The iOS driver runs on
both device sizes. The report has one row per selected scenario and a column
for each target. A mismatch identifies the target, scenario, step and action.
Missing results fail the run. There are no per-client overrides or skips in
the scenario file.

## Action reference

Specify at least one supported output per step. Values must match exactly,
except for the following fields.

- `textContains` checks for a case-sensitive substring of the observed text.
- `image` checks for an image with that accessible label in the OCR.
- `documents` checks exact membership in any order. An extra, missing or
  repeated document fails the check.

| Action | Input fields besides `action` | Available outputs |
| --- | --- | --- |
| `search` | `query` | `document`, `textContains` for the first hit |
| `open` | `document` | `document`, `title`, `textContains`, `image` |
| `page` | `number` | `page` |
| `read` | — | `textContains`, `image` |
| `reprocess` | — | `document`, `title` |
| `collect` | `name` for a new collection containing the open document | `collection` |
| `createCollection` | `name`, `description` for a smart collection | `collection` |
| `relaunch` | — | `count` in the library |
| `checkCollection` | `name` | `documents`, `count` |
| `deleteCollection` | `name` of the selected collection | `count` in the library |
| `upload` | `file` and optional `title` | `document`, `title`, `duplicate` |
| `inspectScan` | — | `orientation`, `originalOrientation` |
| `checkDuplicate` | — | `document` for the first match |
| `duplicates` | — | `documents`, `count` |
| `merge` | `documents` in merge order, keeping the sources | `document`, `title` |
| `editPages` | `order` listing the pages to keep in their new order | `document`, `title` |
| `deleteCreated` | — | `count` in the library |

Use the [corpus](fixtures/corpus.rs) names `january`, `march`, `bicycle`, `hotel` and
`ledger`. The runner maps them to the IDs returned by that client's uploads.
For `upload`, use a filename including its extension. Repeating an upload
of a corpus file must resolve to that same ID. The extra `scan.png` is a
rotated copy of the January scan generated inside the temporary directory.
Within a scenario, `$created` refers to this new scan or a merged copy.
Use it as the document in an `open` step to return to that copy, even
after a relaunch. See [edit-copy.json](scenarios/edit-copy.json).
Page numbers start at one. When an `open` step checks text or images, the
runner also asks the adapter to `read` the opened document.

Each scenario starts in the library. Keep the original documents intact.
Edit only a temporary copy, delete it with `deleteCreated` before creating
another, and remove any temporary collections with `deleteCollection`.
The runner checks that the corpus has been restored after every scenario.

## How Rust invokes the adapters

[The launcher](runner/mod.rs) validates one selection and passes it to
the Rust workers on stdin. HTTP, web and iOS run concurrently in separate
temporary directories, each with its own database, loopback ports and
[deterministic model responses](fixtures/models.rs). Steps within a target
are serial. iPhone and iPad run in sequence with separate libraries.

| Adapter | Invocation | What `search` observes |
| --- | --- | --- |
| [HTTP](http/driver.rs) | Rust calls `Session::perform` directly. | First hit ID and snippet from the public API |
| [Web](web/driver.ts) | [Rust](web/mod.rs) runs `npm test` in `e2e/web/`, which launches Playwright in Chrome. | First rendered card's ID and snippet |
| [iOS](ios/Driver.swift) | [Rust](ios/mod.rs) provisions a [disposable simulator](ios/simulator.rs) with `xcrun simctl` and starts `testSharedScenarios` with `xcodebuild test`. | First result's accessibility ID and label |

[The private adapter connection](runner/driver.rs) lasts for one UI target.
It is separate from the backend API. Each worker binds a fresh loopback port
and gives its test process a random URL in `LOOM_DRIVER_URL`. Xcode forwards
it with the `TEST_RUNNER_` prefix removed.

1. The adapter posts `{"seq":0,"result":{}}` when ready.
2. Rust responds with one action. A `start` action opens the library for
   each journey and supplies the fixture IDs observed so far.
3. The adapter performs the action and posts the matching sequence number
   and observed values. Rust checks them before replying with the next
   action. Expected outputs stay in Rust.
4. Rust replies `{"done":true}` after all selected journeys pass. An
   out-of-order response, timeout, early exit or missing result fails the run.

For example, one response to a ready adapter might be

```json
{"seq":2,"scenario":"Find a hotel receipt by city","input":{"action":"search","query":"Lisbon"}}
```

The next request carries the observed hit. Its numeric ID is local to that run.

```json
{"seq":2,"result":{"document":14,"text":"Northwind Hotel, Lisbon"}}
```

## Extend coverage

For a new shared action, add the input and supported outputs to
[plan.rs](runner/plan.rs), implement the action in all three adapters and
update the [web input types](web/harness.ts). Keep output comparisons in
[scenarios.rs](runner/scenarios.rs). Keep UI controls, navigation, waits
and HTTP requests inside their adapters.

Use additional checks for behavior unique to one platform or protocol,
such as [restart recovery](http/regressions/recovery.rs),
[PDF range caching](web/regressions/cache.spec.ts) and
[device login](ios/Regressions.swift). Browser regressions import `test` from
[fixtures.ts](web/regressions/fixtures.ts) to check page errors and search
requests. Its `library` fixture supports extra uploads and processing delays.

Use fictional files in [testdata/](testdata/) and pair each with a
same-stem Markdown transcript. Register layout, page and image data in
[corpus.rs](fixtures/corpus.rs) and add an upload step in
[upload-library.json](scenarios/upload-library.json). Review each new
binary and update the allowlist in [.gitignore](../.gitignore) and the
pinned SHA-256 in [the privacy check](../script/check-privacy.mjs).
