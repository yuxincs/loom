# Writing Loom scenarios

Add one JSON file to [scenarios/](scenarios/) for each user journey. The
[Go runner](runner/scenarios.go) sends each `input` to the selected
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

The [plan loader](runner/plan.go) validates **every** file before starting any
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
repository root. `make test` invokes `go run ./e2e`. Pass options to the
driver with `ARGS`. For multiple clients, put their flags in one invocation
so the Go driver can build once and coordinate the workers.

| Command | What runs |
| --- | --- |
| `make test-list` | Validate and list the scenarios without starting any clients |
| `make test ARGS="--scenario upload-library"` | Just the upload steps on all clients |
| `make test ARGS="--scenario find-hotel"` | Upload setup followed by the hotel scenario on all clients |
| `make test ARGS="--http --web --scenario find-hotel --scenario file-receipt"` | Two scenarios on HTTP and Chrome |
| `make test ARGS=--scenarios-only` | Every shared scenario on all clients |
| `make test` | All shared scenarios and the additional platform and protocol checks |
| `make test-search ARGS=--list` | Validate the separate search corpus and list its groups |
| `make test-search ARGS=--http` | Upload every search document and run all labeled queries via HTTP |
| `make test-search ARGS="--scenario fieldwork"` | Upload the entire search corpus and run the fieldwork queries on all clients |
| `make test-http ARGS=--strict-ranking` | Require ideal final results for all labeled queries via HTTP |

Use `--http`, `--web` and `--ios` in any combination. The iOS driver runs on
both device sizes. The report has one row per selected scenario and a column
for each target. A mismatch identifies the target, scenario, step and action.
Missing results fail the run. There are no per-client overrides or skips in
the scenario file.

The [search corpus](testdata/search/README.md) turns pairs of synthetic
originals and reference OCR into upload steps. Each group's `cases.json`
supplies queries, relevant document IDs and page citations. The same drivers
run these actions. The runner checks candidate retrieval and displayed order
separately and reports where the fixture reranker missed a labeled answer.

## Action reference

Specify at least one supported output per step. Values must match exactly,
except for the following fields.

- `textContains` checks for a case-sensitive substring of the observed text.
- `image` checks for an image with that accessible label in the OCR.
- `documents` checks exact membership in any order. An extra, missing or
  repeated document fails the check.
- `hits` in a shared scenario checks the first one or two results. For
  example, `"hits": ["january", "march"]` requires those two documents
  to lead in either order. Lower results are ignored. See
  [refine-search.json](scenarios/refine-search.json) for a search by
  account number followed by two searches for individual bills.

| Action | Input fields besides `action` | Available outputs |
| --- | --- | --- |
| `search` | `query` | `document`, `textContains` for the first hit, `hits` for the leading IDs |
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

Use the [corpus](fixtures/corpus.go) names `january`, `march`, `bicycle`, `hotel` and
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

## How Go invokes the adapters

[The launcher](main.go) validates one selection, builds the backend once
with the `loomfixtures` build tag and passes the selected suite to each Go
worker on standard input. `--list` stops after validation.

HTTP, web and iOS run concurrently in separate temporary directories.
Each worker starts its own backend and [local model fixtures](fixtures/models.go)
on fresh loopback ports. It runs one step at a time. iPhone and iPad run in
sequence with separate libraries. A supervisor reaps each worker’s processes,
removes its disposable simulator if needed and deletes its temporary library
on completion, failure or interruption. A [build helper](build.go) owns
the shared backend executable. It removes its temporary directory when
the launcher exits, even if the launcher was forcibly terminated.

The [runner](runner/backend.go) writes a private `config.yaml` in each
temporary library and runs the server and CLI commands from that directory.
HTTP regressions also launch Loom from elsewhere with `--dir` and check
automatic configuration creation, file permissions, preservation of custom
settings, relative paths and isolation from obsolete environment settings.

When the web client is selected, the build helper generates the
[TypeScript client](../api/generated/core.ts), React app and public docs in
its temporary directory. It compiles with `loomfixtures,loomembed`. The
browser loads the app from a server running in a separate library without
any web files. The [asset checks](web/regressions/docs.spec.ts) compare each
response with its build output. The [client checks](web/regressions/client.spec.ts)
use the generated client to upload a PDF, replay the upload, browse, search,
read a byte range and delete the document. The compiler also checks invalid
request shapes. Runs without the web client use the Go-only development
build and need no frontend dependencies.

The [HTTP workflow checks](http/regressions/workflows.go) deliver signed
events to a loopback receiver and restart a disposable server during delivery.
They also check which deliveries survive when a Core 4.1 workflow reconnects.
The [receiver checks](http/regressions/webhook_destinations.go) cover
encrypted storage, key recovery and retargeting. The
[browser checks](web/regressions/workflows.spec.ts) configure loopback
receivers in the form and retry failed deliveries. The fixture build
rejects remote webhook targets.

| Adapter | Invocation | What `search` observes |
| --- | --- | --- |
| [HTTP](http/driver.go) | Go calls `Session.Perform` directly. | Leading two IDs and first snippet from the public API |
| [Web](web/driver.ts) | [Go](web/web.go) runs `npm test` in `e2e/web/`, which launches Playwright in Chrome. | Leading two card IDs and first snippet |
| [iOS](ios/Driver.swift) | [Go](ios/ios.go) provisions a [disposable simulator](ios/simulator.go) with `xcrun simctl` and starts `testSharedScenarios` with `xcodebuild test`. | Leading two accessibility IDs and first label |

[The private adapter connection](runner/driver.go) lasts for one UI target.
It is separate from the backend API. Each worker binds a fresh loopback port
and gives its test process a random URL in `LOOM_DRIVER_URL`. Xcode forwards
it with the `TEST_RUNNER_` prefix removed.

1. The adapter posts `{"seq":0,"result":{}}` when ready.
2. Go responds with one action. A `start` action opens the library for
   each journey and supplies the fixture IDs observed so far.
3. The adapter performs the action and posts the matching sequence number
   and observed values. Go checks them before replying with the next
   action. Expected outputs stay in Go.
4. Go replies `{"done":true}` after all selected journeys pass. An
   out-of-order response, timeout, early exit or missing result fails the run.

For example, one response to a ready adapter might be

```json
{"seq":2,"scenario":"Find a hotel receipt by city","input":{"action":"search","query":"Lisbon"}}
```

The next request carries the observed hit. Its numeric ID is local to that run.

```json
{"seq":2,"result":{"document":14,"hits":[14,9],"text":"Northwind Hotel, Lisbon"}}
```

## Review HTTP snapshots

The [snapshot helper](http/regressions/shared.go) compares stable JSON
responses with the [checked-in expectations](http/regressions/snapshots/).
Array order matters. Variable fields such as elapsed time have separate
checks. The Go runner retains the `INSTA_UPDATE=always` switch for
compatibility. After an intentional change, update the snapshots, inspect
the diff and rerun with updates disabled.

```sh
INSTA_UPDATE=always make test-http
git diff -- e2e/http/regressions/snapshots
INSTA_UPDATE=no make test-http
```

## Extend coverage

For a new shared action, add the input and supported outputs to
[plan.go](runner/plan.go), implement the action in all three adapters and
update the [web input types](web/harness.ts). Keep output comparisons in
[scenarios.go](runner/scenarios.go). Keep UI controls, navigation, waits
and HTTP requests inside their adapters.

Use additional checks for behavior unique to one platform or protocol,
such as [restart recovery](http/regressions/recovery.go),
[PDF range caching](web/regressions/cache.spec.ts) and
[device login](ios/Regressions.swift). Browser regressions import `test` from
[fixtures.ts](web/regressions/fixtures.ts) to check page errors and search
requests. Its `library` fixture supports extra uploads and processing delays.

Use fictional files in [testdata/](testdata/) and pair each with a
same-stem Markdown transcript. Register layout, page and image data in
[corpus.go](fixtures/corpus.go) and add an upload step in
[upload-library.json](scenarios/upload-library.json). Review each new
binary and update the allowlist in [.gitignore](../.gitignore) and the
pinned SHA-256 in [the privacy check](../script/check-privacy.mjs).
