# Loom

Open [the library](http://127.0.0.1:8020/) or [the API documentation](http://127.0.0.1:8020/docs/).
Run commands from the repository root.

| Component | Location | Responsibility |
| --- | --- | --- |
| [backend](backend/README.md) | 127.0.0.1:8020 | One Go process for documents, SQLite, OCR orchestration, search, background jobs, frontend and public docs |
| Model providers | Configurable per task | Region recognition, optional title generation, embeddings and reranking |
| [api](api/) | Local build | OpenAPI contracts for clients and model providers, generated TypeScript and Swift clients, public Swagger UI |
| [frontend](frontend/) | Local build | React and TypeScript app for browsing, reading, editing, merging, searching and uploading documents |
| [iOS](ios/README.md) | iPhone and iPad | Native SwiftUI library, PDF reader and editor, merging, scanner and uploads |

The browser listener stays on loopback. Loom can also serve an
[authenticated HTTPS API for devices](#device-access). Only the Go
backend connects to model providers. See the [provider setup and
compatibility guide](backend/README.md) for what each service receives.

## Development

Install GNU Make, Go 1.26 or later, a C compiler for the ONNX Runtime bindings,
Node with npm, Poppler (`pdfinfo`, `pdftocairo` and `pdftoppm`) and MuPDF
(`mutool`). On macOS use the Xcode command line tools and
`brew install go poppler mupdf-tools`. Run `make help` from the repository root
for the full command list.

```sh
make setup
make build
umask 077
make models DIR=.loom
backend/bin/loom --dir .loom
```

Loom uses the current working directory for the library unless you pass
`--dir DIR`. On first startup it creates the library directory and writes
the [default config.yaml](backend/config.example.yaml) if missing. Existing
files stay untouched. The database, documents and relative paths in the YAML
file all use the library directory. Edit `config.yaml` and restart Loom to
change providers. See the
[configuration reference](backend/README.md#library-configuration) for defaults.

Run `make setup` after cloning or changing dependencies. The default target,
`make build`, [embeds](assets_embed.go) the React app, PDF.js resources and
public API docs in `backend/bin/loom`. Use `make release` for a stripped
binary. Both serve the web app from any working directory without Node.js
or separate web files. Library data, PDF tools, scan models and ONNX Runtime
stay separate.

For fast Go iteration, `make backend` writes a development binary to the same
path. Both the development binary and `make run` read `frontend/dist/` and
`api/dist/` from disk. `make run` uses the current directory by default.
Run `make run DIR=.loom` for the library created above.
Use `make frontend` to rebuild both while the server is running, or start
`make dev` in a second shell for Vite hot updates with the local API proxy.
Use `make ios` for an unsigned iPhone and iPad build with Xcode. `make clean`
removes build products while keeping dependencies, models and library data.

`make models DIR=.loom` installs the two scan models and [ONNX Runtime](backend/internal/ocr/runtime.lock)
in `.loom/models/`. To reuse weights already in the repository's `models/`
directory, set `models_dir: ../models` in `.loom/config.yaml` instead.
Only local scan processing needs these files. Builds and E2E tests
run without weights or ONNX Runtime. SQLite with FTS5 comes with the Go module.

`make api` reads [api/core.json](api/core.json) and generates the
[TypeScript client](api/generated/core.ts), the Swift client in
`ios/Loom/Networking/Core.generated.swift` and public docs in `api/dist/`.
The React app imports the generated TypeScript source directly. The build
also emits `api/generated/core.js` for JavaScript consumers.
`make typecheck` checks for stale generated types and type-checks the client,
frontend, Vite config and web tests. Production builds and the isolated
web suite run the same strict frontend check before bundling.

TypeScript callers can import the same module as the React app. Requests
use the current browser origin by default. In Node, pass `{ baseUrl }` as the
second argument. The same options object accepts a bearer `token` and an
`AbortSignal` in `signal`.

```ts
import { searchDocuments, type DocumentPage } from "./api/generated/core.ts";

const page: DocumentPage = await searchDocuments({ q: "hotel receipt", limit: 5 });
for (const doc of page.documents) console.log(doc.title);
```

To supply your own AI service, implement the roles you need from
[api/ai.json](api/ai.json) and [configure their endpoints](backend/README.md#provider-configuration).
Loom validates that contract separately and keeps it out of public docs and clients.

### Keeping private data out of Git

Keep real libraries and evaluation inputs in the ignored `.loom/` and
`.eval/` directories or outside the checkout. Treat filenames, titles, OCR,
images, queries, embeddings and raw model responses as private. Keep all
benchmarks and their results under `.eval/`, including aggregate reports.
Only synthetic test fixtures belong in Git. The library's `config.yaml`
can contain credentials. Keep it private and restrict its permissions to
the server account (`chmod 600 .loom/config.yaml`).

Enable the local check once per clone from the repository root. If you use
other Git hooks, call `node script/check-privacy.mjs --cached` from your
existing pre-commit hook instead of changing the hooks directory.

```sh
git config --local core.hooksPath .githooks
make privacy
```

Run the worktree check before staging. Review filenames and diffs locally
and add specific files. Git writes objects when you stage a file, before
the hook runs. Avoid `git add -f`. The hook checks the index for ignored paths,
recognizable secrets, document exports and unreviewed binaries. It cannot identify all private
prose. New public binary assets require a reviewed path in `.gitignore`
and a SHA-256 digest in `script/check-privacy.mjs`.

## Backend

Use `/api/v1` for all Core requests, for example `GET /api/v1/documents`.
The server also accepts `/api/…` aliases with the same request format.
Update Core and clients together for [JSON search](#search). The
[public documentation](http://127.0.0.1:8020/docs/) lists the versioned operations.

Configure an [external model provider](backend/README.md#provider-configuration)
under `inference` in the library's `config.yaml`.
The Go backend calls the provider directly. The default base URL is
`http://127.0.0.1:8080/v1`. Providers that implement the earlier document
protocol can use the [migration settings](backend/README.md#migrating-an-existing-installation).

Use [model settings](backend/README.md#model-settings) to change the OCR,
title, embedding and reranking models for a library. `GET /api/v1/settings/models`
shows the active choices and saved overrides. `PUT /api/v1/settings/models`
replaces those overrides in SQLite and takes effect without restarting Loom.
Saved model overrides take precedence over the YAML defaults. Restart
the server after editing the file.

```sh
umask 077
backend/bin/loom --dir .loom
```

To import a snapshot from `.eval/` next to `.loom/`, add
`import_dir: ../.eval` at the top level of `.loom/config.yaml` before
starting Core. The snapshot needs `documents.json`, `metadata.json`,
`raw_documents/index.json` and all originals. Core copies the files into
its own archive. The first startup after an upgrade also archives available
external originals. Allow space for a copy of the import. Remove `import_dir`
after the first successful import. A repeat import skips paths already
handled, including documents deleted from Loom.

With `--dir .loom`, Core stores uploads under `.loom/originals/` with UUID
names. SQLite stores paths, metadata, extracted text and job state in
`.loom/loom.sqlite`. Core processes pending uploads on startup and
prioritizes them over backfill.
Manual titles take precedence. Failed OCR leaves the original downloadable.

### Local search models

With `llama-server` installed, fetch the two pinned Q8_0 models and start each
provider in its own terminal. The launchers listen on loopback and use local
weights only. See [provider setup](backend/README.md#example-with-llamacpp-and-ollama)
for OCR, model overrides and other providers.

```sh
make search-models
sh backend/run-embedding.sh
sh backend/run-reranker.sh
```

Add the two search endpoints under the existing `inference` key in
`.loom/config.yaml`. Keep the other roles in that section and restart Loom.

```yaml
inference:
  embedding:
    url: http://127.0.0.1:8081/v1
  rerank:
    url: http://127.0.0.1:8082/v1
    score: logit
```

### Database upgrades

To switch an existing library from the Rust server to Go, build the new
binary and [install the scan runtime](backend/README.md#scan-processing)
first. Stop the old server and any refresh commands, then back up the
entire library. Write the same provider configuration and model IDs into
`config.yaml` in the existing library directory. Omit `import_dir` and
start `backend/bin/loom --dir /path/to/library`. The Go server reads the
existing database, resumes pending work and reuses compatible vectors.
Switching binaries alone does not trigger OCR.

At startup, [Core](backend/main.go) runs the
[document and chunk migration](backend/internal/library/migrate.go) before starting
workers. It reads SQLite's `PRAGMA user_version`, upgrades older libraries
and commits the version and schema changes in the same transaction.
Version **6** builds the [document-level FTS5 index](backend/internal/db/schema/ranking/fts.sql)
from existing rows. Triggers update the index in the same transaction as a
document insert, edit or deletion. The migration preserves existing vectors.
A newer version stops startup.

The default embedding model has changed to Qwen3-Embedding-0.6B. Switching
from 4B queues a resumable vector rebuild. Existing text remains searchable
with BM25 throughout. To keep a 4B index, [retain the original model, identity
and dimensions](backend/README.md#reusing-an-existing-index-with-another-provider).

Other tables, including [OCR jobs](backend/internal/refresh/service.go),
[upload receipts](backend/internal/files/reservations.go) and
[workflows](backend/internal/db/schema/workflows.sql), have separate startup checks
for missing tables or columns. For a rollback, restore a consistent backup
of the library directory. Changing `user_version` by hand cannot undo an
upgrade or restore removed fields.

### Originals and modified files

- `originals/<uuid>.<ext>` keeps the original bytes for each upload or
  import. Core marks these files read-only to prevent accidental writes
  through symbolic links. The first assembled PDF is a merge's original.
- `modified/<Loom title>.<ext>` is a relative symbolic link to the original
  while it is unchanged. A page edit or scan correction gives the document
  a regular file here. The name follows the current title, including a new
  title after reprocessing. A rename reuses the existing corrected bytes.
- `revisions/<uuid>.pdf` holds the current page-edited input so subsequent
  OCR starts from the edited pages without applying scan corrections twice.
  If it needs no corrections, the modified PDF shares its bytes through a
  hard link. Superseded revisions are removed.

The filename keeps the title's spelling and a single matching extension.
Loom substitutes hyphens for slashes, backslashes, colons and control
characters. It trims periods and whitespace at the ends and limits the stem
to 240 UTF-8 bytes at a grapheme boundary. An empty result becomes `Untitled`.
Only filenames change. The title in the library keeps its original text.
Names that collide after case folding or Unicode normalization take the
next free suffix, such as `Invoice (2).pdf`. Loom releases suffixes when
conflicts disappear and leaves unrelated files alone.

When a document changes, the reader offers both **Original** and **Modified**.
Use `GET /api/v1/documents/{id}/file?variant=original` for the initial file or
`variant=modified` for the edited and corrected document. The default
`variant=source` returns the current pages before scan corrections for PDF
readers that apply the page map themselves. All variants support byte ranges.

The transaction changing a title or file reference also records a
`pending_files` task. `modified_files` maps the current name to its document,
and `pending_file_names` reserves any new name before publication.
Core writes the modified version under a temporary name, checks the current
revision again and renames it atomically. It syncs the directory before
clearing the task. Startup retries interrupted work. Core rebuilds missing
modified files on startup or download, using the stored page corrections.
Keep the database, originals, revisions and OCR images together in backups.
If you configured [webhooks](#upload-workflows) through the web app, also
back up the library's `webhook.key` securely. The modified directory can be rebuilt.

### Duplicate documents

Core checks a SHA-256 fingerprint of the upload before OCR. Identical bytes
open the existing document, even if its name, device or upload key differs.
The first title and current processing job stay in place. Two concurrent
uploads resolve to the same document. If an existing original has gone
missing, a fresh upload can still create a usable copy.

**Duplicates** lists existing file copies and possible repeat scans. For a
text match, two ready documents need the same known page count and the same
visible OCR text after normalizing case, whitespace and Markdown formatting.
At least 64 letters or digits must remain. Numbers and punctuation matter.
Different files are always kept, even when their transcripts match. A typo
in one transcript can prevent a match. Open the match list in the reader to
compare the documents.

Core fingerprints existing and imported files once at startup. Edits replace
the active file fingerprint, and OCR refreshes replace the text fingerprint.
The comparison uses the current document bytes, independent of display
corrections. Deleting a document drops its fingerprints in the same transaction.
`GET /api/v1/documents?duplicates=true` lists documents with matches. To search
within them, send `"duplicates": true` in the search body. The library-wide
`duplicate_total` counts documents once each.
Document details include `duplicate_matches`, with file matches first.

### Scan orientation and deskew

Loom checks each rendered page for quarter turns with Paddle's PP-LCNet, then
looks for slight tilt in the rows of text. It uses the corrected page for
layout, OCR and figure crops. Core stores a small `page_corrections` array
with the transcript. It renders corrected previews on demand and saves a
corrected copy for download. A correction changes the preview revision.

The web and iOS readers let you switch to the original orientation.
Use `original=true` on a thumbnail request to bypass corrections. The
modified PDF retains text and vector content. Corrected JPEGs are encoded
at quality 95, and corrected HEIC/HEIF images use PNG. Use the original for
signed PDFs or exact image bytes. Page edits and merges carry each sheet's
correction to its new position. Existing scans gain corrections on their
next [OCR refresh](#refresh-existing-ocr) with the current backend.
The detector handles straight text lines. It skips ambiguous angles and
does not flatten curled pages or correct perspective.

### Device access

The [iOS client](ios/README.md) connects directly to Core. Open
[ios/Loom.xcodeproj](ios/Loom.xcodeproj) and choose the Loom scheme.

The default browser and API at `http://127.0.0.1:8020` trust local callers.
The top-level `bind` setting accepts only loopback addresses. Keep this
listener private and never proxy it to devices. For a phone or tablet,
enable the separate HTTPS listener. Only the Core API and its
compatibility aliases are available there.

Use an IP address on the intended interface and a PEM certificate chain for
the hostname the device will connect to. Keep the matching private key
outside the served directories and restrict file permissions. Add an
`https` section to `config.yaml`, replacing the example IP and paths.

```yaml
https:
  bind: 192.0.2.10:8443
  cert: /path/to/fullchain.pem
  key: /path/to/private-key.pem
```

Set all three fields together. A missing setting or an unreadable key
or certificate fails startup. Restart Core after changing the certificate.
The app should connect to the HTTPS hostname with normal certificate
validation. Keep provider listeners private.

Pass the initialized library directory to the Core CLI on the server.
These commands work while Core is running.

```sh
backend/bin/loom --dir .loom device create "My phone"
backend/bin/loom --dir .loom device list
backend/bin/loom --dir .loom device revoke 1
```

Creation prints a JSON object with `id`, `name` and a random `token` once.
Copy the token privately into device secure storage. SQLite holds its
SHA-256 digest. Each token grants full access to the same library, including
deletion, until revoked. List devices to find the ID to revoke. Revocation
takes effect on the next request and survives a restart.

Send `Authorization: Bearer <token>` on **every** HTTPS request, including
original files, page previews and OCR images. Keep credentials out of URLs
and logs. A missing or invalid token returns `401` and a Bearer challenge.
The local listener lets the browser omit credentials, but rejects invalid
ones. Both listeners reject cross-site browser requests. The
[Core OpenAPI contract](api/core.json) describes these responses.

### Retrying uploads

For each logical upload, generate a random key such as a UUID and persist
it with the client's pending upload. Send it as `Idempotency-Key` on
`POST /api/v1/documents`. Reuse that key for every retry, including after an
ambiguous timeout. A new key still checks for identical file bytes.

| Result | Meaning |
| --- | --- |
| `201 Created` | Core stored the document and queued ingestion. |
| `200 OK` with `upload_duplicate: true` | The same file already exists. Core returns its current details and skips ingestion. |
| `200 OK` with `Idempotency-Replayed: true` | Same document ID and current details. No new OCR job. |
| `400 Bad Request` | Invalid request, including a repeated or malformed key header. |
| `409 Conflict` | The same key was used with different file bytes or a different trimmed title. |
| `410 Gone` | The matching upload was deleted. A late retry cannot restore it. |

Each device has a separate key space. Local requests without a token share
one key space. Keys are case-sensitive, 1–128 ASCII letters, digits or
`.`, `_`, `~`, `-`. Filenames and multipart boundaries can change on
retry. The key is optional. Only a key preserves the original response ID
across edits or deletion. The React dialog retains its key across retries until the user
changes the selection or submitted title, or closes the dialog.

Core records the pending original before writing it. Startup discards
interrupted files only when their generated names are still pending and no
document references them. One SQLite transaction creates the document,
ingestion job, hashed upload receipt and any matching workflow deliveries,
then clears the pending marker.
One document can have receipts from several devices. Replaying a duplicate
also returns `upload_duplicate: true`. Deleting a document clears its ID in
every receipt. The hashes remain for future retries.

### Upload workflows

In the web sidebar, open **Workflows → New workflow**. Enter a name and
the HTTPS URL of a receiver you trust. If it checks signatures, enter its
signing secret. Select **Create** and upload a new file. Reopen **Workflows**
to see the last successful delivery or retry failures.

Changes take effect immediately. Loom shows the saved host and signing
status. To change the address, edit the workflow and choose **Replace URL**.
Enter a new secret if the new receiver expects signatures. Changing the
destination discards pending and failed deliveries for the old address.

Loom queues `document.uploaded` when it accepts the file. Delivery is independent
of OCR. The event includes the document ID, MIME type and page count. File
contents, OCR text, titles, filesystem paths and device credentials stay out of
the request. Identical uploads, request replays, imports, edits, merges and
reprocessing skip this trigger.

Loom encrypts saved URLs and signing secrets with a key in the library's
`webhook.key` file. To reconnect an older workflow that has no saved URL,
edit it and enter the original URL and any signing secret. This keeps queued
deliveries. See the [webhook contract](backend/README.md#upload-webhooks)
for signing, key recovery, retries and API configuration.

### Collections

Upload a document without choosing a category or collection. Loom keeps
every document in **All documents**. To find a sender, search for its name
in the title or OCR text. For an ongoing group, create a collection with a
description such as “Electricity bills from Acme Energy.”

Schema version 4 removed inherited document types. Version 5 removes sender labels.
Imports skip both fields. The original export, document IDs, titles,
text, files, vectors and collection memberships stay intact. Core contract
revision 3 dropped the old sender property from lists and details. Update older
clients that require it before upgrading Core.

- Create a collection with a name alone to group documents by hand. Open
  **Manage collections** in the reader to add or remove a document.
- Add a description such as “Electricity bills for my apartment” to enable
  automatic matching. Core checks existing ready documents, new uploads,
  imports and changed OCR text. A document may match several collections
  or none. Selecting a collection scopes browsing and search to its members.
- Manual additions and exclusions take priority over matching. Editing the
  description recalculates automatic membership. Renaming costs no inference.
  Clearing the description keeps current members as a manual collection.
  Deleting a collection leaves every document in the library.

Matching existing text requires the reranking provider. New scans need OCR
to reach the ready state. Embedding runs independently.

Core compares the description with each document's structured passages via
`/v1/rerank`. It sends up to ten passages per request. A raw BGE score above
−3.75 on any passage admits the document. Using an absolute cutoff lets Loom
leave a collection empty when no passage is relevant. Search still uses the
original ranking order without a cutoff. Recheck the threshold when
changing the reranker or its score scale.

The collection queue is separate from ingestion. Core commits each job to
SQLite alongside the publication or rule change. It checkpoints the next
passage for long documents, retries after service failures and resumes on
startup. Each job has a unique ID. Replacing the text or description,
overriding a decision, or deleting either owner cancels the old job and
prevents its result from changing membership. An empty queue has no timer.

Use `GET /api/v1/collections` to list collections and their counts.
`GET /api/v1/documents?collection={id}` filters the library. Each document
lists its memberships in `collection_ids`.
The `pending` field counts ready documents still awaiting a decision.

### Restart safety

Core takes an exclusive OS lock on `core.lock` for the data directory.
The OS releases ownership if Core exits, even after a crash. Keep the lock
file in place. SQLite uses WAL and full synchronous commits. An upload syncs
the original before inserting the document and its `ingest_jobs` row in
one transaction. Core then works through these checkpoints.

1. Loom stores OCR content, page offsets, image references, and any existing
   or locally generated title in one transaction.
2. If a title model is configured and the title is blank, Loom saves its
   suggestion before indexing. After a crash, indexing can reuse the OCR
   and the title. Indexing marks the document ready and removes its job.
3. Each missing passage vector is pending work. The worker commits one
   embedding at a time and checks the original input before writing it.

Restart Core with the same data directory to resume unfinished work.
An interrupted HTTP call may repeat. Results already committed to SQLite
survive restarts. Connection failures and unavailable AI services retry with
a persisted backoff from two seconds to five minutes for uploads. Rejected
inputs fail promptly. Invalid extraction results, repeated upstream 502
responses and local processing errors have a five-attempt limit.
Deleting a document also cancels its pending work and retires its files.

After draining ready jobs, Core waits for a notification or the earliest
`ingest_jobs.retry_at` deadline. It sets no timer for an empty queue.
A newly committed upload wakes the worker immediately and leaves existing
retry deadlines intact. On startup Core reconstructs the queue from SQLite.

One backend process owns each library. A process supervisor is separate from the
library's ability to resume when restarted.

### Passage indexing

Core parses the Markdown body and packs neighboring blocks into embedding
inputs of at most 1,500 Unicode characters. A section that fits stays together,
including its heading and subheadings. Larger sections break between paragraphs,
lists, quotes, code blocks and tables. Later passages can carry a short heading
path for context.

Markdown pipe tables and HTML tables from OCR stay whole when they fit.
Larger tables break between rows. Continuations repeat available column labels
in the embedding input. For HTML without explicit headers, Core also considers
a short first row of text-only cells as possible labels and retains it as data.
An intact row takes priority over optional context. A single oversized row,
paragraph or code block falls back to overlapping windows that prefer lines,
sentences and words, with at most 150 characters of overlap.

Each `document_chunks` row stores an exact slice of `title + "\n" + content`,
its ordinal and half-open character offsets, and its model ID and little-endian
f32 vector. Only the embedding input includes the separate `context` prefix.
Search snippets and OCR text retain the source wording.

Each passage stores a model ID next to its vector. The provider's
[embedding configuration](backend/README.md#embedding-identity) defines
the revision and width. The legacy profile discovers its identity via
`GET /v1/embeddings/model` and checks again during active indexing.
A response for a different model, a deleted passage or a superseded
input cannot overwrite the current text.

On a model or width change, `embedding_replacements` queues incompatible
chunks by document ID and ordinal. Each old vector stays under its original
model ID until a validated replacement arrives. Reverting the configuration
reuses any vectors that still match. Search never compares different vector
spaces, and deleting the chunk also cancels its replacement job.

The worker reuses vectors across the library only when the exact embedding
input (`context || text`), model ID and vector length all match. A short suffix
index narrows the lookup and the complete input is then compared. A repeated
passage still has its own ordinal and offsets. There is no independent vector
cache to clean up after the last owner is removed.

During the initial splitter migration on unchanged source text, the
`searchable_chunks` view serves prior passages until the new ones are ready.
An OCR change removes obsolete passages and vectors immediately, including
any unfinished migration for that document. Only current text remains
searchable. Keyword matching is available while new embeddings are pending.
Refreshing identical text does not rewrite the passages. Indexing resumes
after restart.

Document IDs use SQLite AUTOINCREMENT. DELETE /api/v1/documents/{id} removes
the metadata, refresh job, both passage sets, collection memberships and
pending matches in one transaction via
ON DELETE CASCADE. The same transaction queues removal of its managed
original, working PDF and modified file or link. Cleanup survives a restart
and leaves external import files alone. A fresh upload can create a new ID.

### Library and search

Drop one or more PDFs, JPEGs or PNGs anywhere in the web app to upload them.
The limit is 32 MiB per file. The Upload form also accepts a batch. When
the form is open, a drop changes its selection and waits for submission,
so a single document can still have a custom title. Each file has its own
retry key. If one transfer fails, the other documents remain available.

Open a new document from the upload list or library as soon as Core accepts
its original. The web app uses the local filename while it waits for a
suggested title. The optional `processing_stage` field in the upload, list
and detail responses drives the progress indicators. OCR includes title
generation, indexing includes passage embeddings, and matching checks smart
collections. A `ready` document can still be indexing or matching. The
indicator disappears once that work finishes. The reader keeps its page
position as the OCR text arrives.

The React library renders a moving window of grid or list rows. Scrolling
requests nearby ranges from Core in batches of 80. The scrollbar can jump
directly to any range.

At browser widths of 1,100 px and up the PDF reader shows the original and
the OCR transcript side by side with one vertical scrollbar. Each PDF page
shares a row with its OCR text. Screen readers can identify each page
without a visible page header. Long tables expand that row so
the next pair always starts together. Thumbnails jump to the whole row.
Narrower screens keep the Original and OCR text switch. The reader preserves
your place across the switch, zoom changes and thumbnail sidebar changes.
The sidebar starts open for multi-page PDFs on desktop and opens as a drawer
on phones. The web reader uses a locally bundled PDF.js worker to read the
current PDF from `GET /api/v1/documents/{id}/file?revision=…`. Core supports
single byte ranges. Only the pages around the viewport are rendered, at
the current zoom and display density. The library and sidebar use small
thumbnails. Text embedded in a PDF can be selected and copied. Links to
other pages follow the current page order, and web links open separately.
Scan corrections apply to the page, selection and links together. For
image-only scans, selectable text is available in the OCR pane.

The web, iPhone and iPad readers keep recently opened PDFs and OCR details
in memory. Each browser tab or signed-in library has a least recently used
cache keyed by document ID, capped at 16 documents and about 64 MiB of
payloads. The browser retains just the PDF byte ranges it reads. iOS caches
the source file when it fits. Both load OCR figures on demand.

List rows and full details share a `detail_revision` that covers OCR text,
page offsets, images, metadata and matches. The separate `revision` validates
the file. New OCR can replace a transcript while reusing the same PDF.
Reopening a document after five minutes without validation rechecks its
details. Readers keep checking Core during processing. Deleting a document
or merging it with source deletion enabled evicts its entry.

Library covers and PDF sidebar thumbnails have a separate in-memory LRU
cache. Each tab keeps up to 128 images or 16 MiB of compressed data. Each
iOS library keeps up to 128 images or 40 MiB of decoded pixels. Both limits
apply at once. The keys distinguish the document, file revision and
rendering, including the source page and orientation for page previews.
Changing only the OCR text leaves previews valid. Overlapping requests
for the same preview share one fetch or render.

On the web, the trash button opens a small confirmation next to the
button. Press Escape or click outside to cancel. Removing a collection
keeps its documents in the library.

The OCR view renders sanitized Markdown, including
images, pipe tables and HTML tables. It loads images as they approach the
viewport and reserves space from their intrinsic dimensions. The reader
accepts document images and inline base64 PNG, JPEG, GIF and WebP sources
up to 12 MiB encoded. It suppresses remote loads, arbitrary file and API URLs,
scripts, SVGs and live forms.

Document details expose `page_ranges` with one entry per physical page.
The one-based `page` identifies the sheet in the original. Zero-based
`start` and `end` delimit its text in `content` by Unicode scalar value,
excluding the end. They exclude the title prefix used by the search index.
An empty page has equal offsets. For older transcripts without a map, the
web reader uses standalone `<!-- page-break -->` markers when they account
for every page in the PDF, including blank pages. Some older OCR batches
lost the breaks where they joined. Those transcripts stay continuous until
a [fresh OCR pass](#refresh-existing-ocr) supplies the missing boundaries.

Document details include an `images` array with IDs, source keys, page
numbers and dimensions.
Use `GET /api/v1/documents/{id}/images/{imageId}` to fetch a PNG. Source keys
may repeat across PDF sections. Resolve occurrences in reading order. Only
published images belonging to that document can be read.

### Editing and merging PDFs

Open a multi-page PDF and drag its thumbnails into order. **Edit pages**
also offers move and remove buttons. With a thumbnail focused, use
Alt+Up or Alt+Down to move it and Delete in edit mode to remove it. Keep
at least one page. The PDF and OCR previews change together. **Undo**
reverses one change and **Cancel** discards the draft.

**Save** keeps the document ID, manual collection choices, date and tags.
Core retains the first original alongside the
[modified download](#originals-and-modified-files).
Removing pages is unsuitable for secure redaction. Rewriting a PDF can
invalidate digital signatures.

Choose **Merge documents** in the library or reader to combine 2–100
distinct PDFs, JPEGs or PNGs. Select and order the sources, then choose
**Merge into PDF**. **Delete source documents** starts checked on the web
and iOS. Clear it to keep the individual documents and their originals.
Loom syncs the merged PDF to disk before committing the new document and
any selected deletions together. Failed merges leave the sources intact.

Core assembles the PDF, reuses OCR text and figures in page order, and
regenerates the title, currently Loom's only AI-generated metadata field.
This replaces even a manually supplied title. All-blank selections use
`Untitled`. Older documents with incomplete page boundaries can be merged
whole. Per-page editing requires a complete map. Loom never runs OCR as
part of a save or merge.

Core publishes the new file, transcript, image references, title and
passages together. A failed title request leaves the library unchanged.
Rechunking reuses vectors wherever the full input, model ID and dimensions
still match, including across source documents. Removed passages disappear
from search immediately. Missing embeddings and smart collection matching
finish in the background.

Clients send the current opaque `revision` from each document. Thumbnails
and downloads accept the same optional query parameter to keep displayed
pages in sync with the transcript. A stale revision returns HTTP 409.
For example, to retain page three followed by
page one, send `{"revision":"…","pages":[3,1]}` to
`PUT /api/v1/documents/{id}/pages`. For `POST /api/v1/documents/merge`, send
`{"sources":[{"id":3,"revision":"…"},{"id":1,"revision":"…"}],"delete_sources":true}` and a
unique `Idempotency-Key` header. Reuse that key when retrying the same merge.
Change it when the order, revisions or deletion choice changes. Older
clients that omit `delete_sources` keep the sources. A retry with the same
key returns the saved PDF even if its sources have already been deleted.

### OCR image storage

Loom crops figures locally and spools each distinct PNG once to an
anonymous file. A legacy provider can instead supply a multipart manifest
and PNGs. Loom verifies each image in memory and stores it under
`images/<first hex digit>/<sha256>.png` in the library directory. SQLite
holds the references in `document_images`. Reads verify the file hash.
Core can crop the original on demand if the file is missing or damaged
or an old record has only geometry. See
[backup requirements](#originals-and-modified-files).

1. Core locks the affected hash directories in sorted order and commits a
   `pending_image_tasks` row for each digest before writing. It syncs the
   file and directory, then attaches the references and removes the tasks
   in the same transaction that checkpoints OCR. A retry verifies existing
   files before reusing them.
2. Removing the final reference, including a staged reference, creates a
   pending task in the deletion transaction. Shared images stay in place.
3. On startup and after changes, a worker locks each affected directory,
   checks the current references again, unlinks unused files, syncs the
   directory and acknowledges the tasks. Missing files are safe to retry.
   If a writer holds the directory lock, cleanup resumes when the OS
   releases it. Only a failed cleanup needs a retry timer. The worker
   requires neither AI nor a scan of the image directory.

To attach images from a legacy MiniCPM recovery export, stop the server
and run `backend/bin/loom --dir .loom import-images PLAN CROPS ORIGINALS`.
Pass the JSON Lines plan file, the crop directory and the directory of
source originals in that order.

### Search

Browse with `GET /api/v1/documents`. To search, send
`POST /api/v1/documents/search` with `Content-Type: application/json`.

```json
{"q":"bicycle repair","semantic":true,"limit":30,"offset":0}
```

The body requires a nonblank `q` of up to 256 characters. Include any
`collection`, `ids`, `duplicates`, `sort`, `offset` and `limit` filters in
that same body. Both operations return a `DocumentPage`. Clear the search
field to resume browsing.

Core rejects `q` and `semantic` on GET and any query string on the search
endpoint. This keeps terms out of URLs and ordinary access logs. Disable
request body logging on proxies that handle library traffic.

The web and mobile search field uses two signals.

- **BM25** scores each document in SQLite FTS5. Title, OCR text, tags and date
  have weights 8, 1, 5 and 5. Any matching word can retrieve a document.
  A single identifier such as `AC-105` matches adjacent tokens. Search terms
  are literal, so punctuation and FTS operators cannot change the query syntax.
- **Qwen3-Embedding-0.6B** produces a 1,024-dimensional query vector. Go computes
  exact cosine similarity over compatible chunks read from SQLite. Each document contributes its best passage.

For each query, Core scales the observed scores for each signal separately
to 0–1 within the filtered set. A missing score contributes zero. If all
matches for a signal have the same score, each match receives one. Core
adds the scaled BM25 score to twice the scaled cosine similarity. Exact
titles come first, with document ID breaking remaining ties. Changes to
this weighting need no new embeddings or database migration.

BGE reranks the first 50 documents in one request, keeping exact title
matches first and preserving the retrieval order on ties. It sees each title
and up to 220 characters from the selected passage. Each search range uses
the same pool, including when the client asks for only the first few hits.
See [provider setup](backend/README.md#example-with-llamacpp-and-ollama)
for the 25-slot llama.cpp configuration and compatibility with providers
that accept ten documents.

The web client highlights the selected OCR passage in the results and
scrolls to it when a document opens. Direct matches for the search terms
are marked separately. On narrow screens the reader opens to the OCR view
for a matched passage. In split view the PDF follows the same scroll position.
Search summaries may include `snippet_range`, a start-inclusive, end-exclusive
range of Unicode scalar values in `content`. It excludes the indexed title
and is only valid for the matching `detail_revision`. A new query can point
to a different passage in the same cached transcript. When Core cannot locate
the passage reliably, the reader still marks matching words.

Relevance search gives no preference to newer documents. Core reserves no
slots for recent matches and never uses recency to reorder close scores or
break ties. Date terms in the query can still match a document's date.
The library opens newest first when browsing without a query. Explicit
newest, oldest and title sorts bypass reranking.

The API returns BM25 results for text queries unless the body includes `"semantic": true`.
Bundled SQLite includes FTS5. A nonempty search has a two-second target.
The [backend budget](backend/internal/httpapi/server.go) leaves 400 ms for the
client's typing delay, transfer and rendering. The remaining 1,600 ms cover
device authentication, query embedding, retrieval and all reranker requests.
If embedding fails or reaches 1,300 ms from the start of the request,
Core uses BM25. If reranking fails or runs out of time, Core keeps the
combined order and discards any partial scores. An unavailable database
can return HTTP 503. Empty browsing and background jobs have separate limits.

### Reprocess a document

Choose **Reprocess** in the web reader or **More → Reprocess & Replace
Title** on iPhone or iPad. This runs scan correction, OCR, image extraction
and title generation against the current file. It replaces even a custom
title. The document ID, original bytes and date stay intact.
Core updates duplicate matches, rebuilds passages, reuses embeddings for
unchanged inputs and checks smart collections again.

`POST /api/v1/documents/{id}/reprocess?revision=…` returns the document with
HTTP 202. Pass the revision you viewed to detect a conflicting edit (409).
The request shares any extraction already underway. User requests take
priority over queued background documents and resume after a restart.
Follow `processing_stage` until it disappears. The prior result remains
readable during extraction. If replacement fails, `reprocess_failed` is
true and the same action retries the request.

### Refresh existing OCR

Pass the same library directory as the running backend. The refresh
command reads its provider configuration from the same `config.yaml`.

```sh
backend/bin/loom --dir .loom refresh --start
```

The command reads originals in place and processes PDF sections of up to
20 pages and 32 MiB. It splits rejected sections and can retry an individual
page rendered at 216 dpi and then 120 dpi.
This changes only the input to OCR. The PDF in the library stays intact.
Core converts HEIC via macOS `sips` and parses CSVs directly into Markdown tables.

Each completed PDF section is checkpointed in `ocr_refresh_parts` with the
original's SHA-256 hash, a processing version, its page range, recognized
text, page offsets and timings. Core adjusts the offsets when it joins the
sections. Its images are staged in the same transaction and hidden
until Core publishes the replacement. Both CLI and viewer retries reuse
only contiguous valid sections of the same source. Staging the full document removes the section
checkpoints atomically.
Deleting the owning document removes the checkpoints too.

After an interruption run `backend/bin/loom --dir .loom refresh --resume`.
Use `backend/bin/loom --dir .loom refresh --retry` to requeue failures.
For automatic recovery, set `resume: true` under `refresh` in `config.yaml`.
Setting `refresh.port` selects the legacy loopback OCR endpoint for bulk
recovery and enables automatic resume.
Only pending jobs resume automatically. Failed jobs require a manual retry.

The CLI signals the running Core through `refresh.pipe`, an owner-only
Unix named pipe in the library directory. Signals contain no document data.
Core checks SQLite after each committed document, even during a long batch.
The OS releases `refresh.watch` when the CLI exits, so Core can catch up
after a crash between commit and notification. Core also checks for an
active CLI on startup. `refresh.lock` allows only one batch writer. Keep
these files in place while running. They are recreated on startup and can
be omitted from backups. An offline CLI still stages results for the next
Core startup.

Core publishes the staged OCR and rebuilds passages in one transaction.
Bulk refreshes preserve titles, metadata, original files and IDs unless
someone explicitly requests **Reprocess** for a document. Failed extractions
preserve the existing text. Set `defer: true` under `refresh` in
`config.yaml` to hold staged background results during a benchmark. Remove
that field and restart Core to apply them.

### Development metrics

Open **Development metrics** in the sidebar or request `GET /api/v1/metrics`.
The dialog refreshes every ten seconds. Each row uses the latest 10,000
successful samples, in milliseconds. P25, P50, P75, P90 and P99 use linear
interpolation at rank `(n - 1) × p` in ascending order. A dash means that no
samples have been collected. The latency table contains only operation names,
durations and an ordering key.

| Operation | Measured interval |
| --- | --- |
| OCR | Active extraction time per original, including transfer and all PDF sections. Native CSV conversion and downtime between retries are excluded. |
| Metadata generation | Local title extraction or a validated model reply. Bulk refresh preserves existing titles. |
| Embedding | One call from Core through validation of a passage or query vector. |
| Reranking | Preparation, provider request and validation of one candidate pool. |
| Search | Last input through the first rendered result window or empty state, including debounce and any network or inference time. |

The browser and iOS client report a single duration per completed search
via `POST /api/v1/metrics/search`. Browser cache hits count. Aborted searches,
background tabs, failed searches, scrolling and automatic refreshes do not
submit samples.

## Verification

Run `make test` from the repository root. All Make test targets call the
same `go run ./e2e` driver. The Go harness builds an isolated
backend with the `loomfixtures` build tag, then starts the HTTP,
web and iOS clients in parallel. Each gets a private temporary directory,
backend, database, loopback ports and deterministic model fixtures. Tests
within a client run serially. Each target starts with an empty library.
The shared `upload-library` steps import five [synthetic documents](e2e/testdata/)
through the HTTP client, Chrome or the iOS app. The harness checks the
uploaded files, generated titles, OCR and indexing before continuing.
No model downloads or running deployment are needed.

The full suite requires the Go and PDF tools listed under [Development](#development),
Node, Chrome and [Xcode with the iOS simulator runtimes](ios/README.md#development).
Install the web dependencies once or when their lockfiles change.

```sh
make setup
make check
make test
```

| Command | Coverage |
| --- | --- |
| `make test-http` | Public HTTP API, legacy compatibility, storage invariants, provider failures and crash recovery |
| `make test-web` | React in headless Chrome, including the reader, cache, uploads, edit retries, metrics and public docs |
| `make test-ios` | SwiftUI over authenticated HTTPS on fresh iPhone and iPad simulators in sequence |
| `make test ARGS="--http --web"` | HTTP and browser tests in parallel without Xcode |
| `make test-list` | Validate and list the shared scenarios without launching clients |
| `make test ARGS="--scenario upload-library"` | Test only the five initial uploads on every target |
| `make test ARGS="--scenario find-hotel"` | Upload the library and run the hotel search on every target. Repeat `--scenario` to select more |
| `make test ARGS=--scenarios-only` | Run all shared scenarios without the additional client checks |
| `make test-search ARGS=--http` | Upload 24 synthetic documents and run 72 labeled searches via HTTP |
| `make test-search` | Run the same document and query set on HTTP, Chrome, iPhone and iPad |

The [search corpus](e2e/testdata/search/README.md) pairs each document with
page-level OCR and each answer with a supporting quote. The runner checks
retrieval and client ordering separately and reports final ranking misses.
Use `--strict-ranking` to make every final ranking miss fail the run.

Add one JSON file per journey under [e2e/scenarios/](e2e/scenarios/).
The filename without `.json` is the scenario ID. The [Go runner](e2e/main.go)
calls the HTTP adapter directly and starts Playwright and XCUITest as
child processes. Each adapter performs the same actions and reports what
the user sees. Go checks the expected outputs for every target.
See [Writing Loom scenarios](e2e/README.md) for examples and the
[adapter protocol](e2e/README.md#how-go-invokes-the-adapters).

The default run includes additional checks for protocol and platform behavior.
Runs that include the web client embed the frontend and public docs in the
shared test binary and check every served asset against the isolated build.
The optional `E2E_WEB_GREP='editing\.spec' make test-web` filter narrows the
additional browser checks and always includes the shared workflows. The
report shows a row per scenario with results and timings for each target.
Missing results and client failures fail the run. Total time includes cleanup.
Use `/usr/bin/time -p make test` to include compilation.

`make lint-go` checks formatting across platforms and runs
[golangci-lint](.golangci.yml) on all Go packages with and without the
`loomfixtures` tag. This includes vet and a ban on direct `unsafe` imports.
`make setup` and the first lint run install the version pinned in
[`script/lint-go.sh`](script/lint-go.sh) under `.cache/tools/`. No global
installation is required. Use `make fmt` to apply gofmt. Run `make lint-fix`
to apply automatic Go fixes in both build modes, format the sources and
rerun the Go checks. It exits with an error if any findings remain.

`make lint-ts` runs [Oxlint](.oxlintrc.json) across the repository and rejects
explicit `any` types. `make typecheck` catches implicit `any` in the generated
client, frontend and Playwright adapter. Both checks run as part of `make lint`
and `make lint-fix`. The fixer reports `any` without rewriting your code.
Choose a specific type or narrow `unknown` before use.

`make check` adds Go module verification, private API validation and both scenario lists.
For intentional HTTP golden changes, run `INSTA_UPDATE=always make test-http`,
review [the snapshots](e2e/http/regressions/snapshots/), then rerun with updates disabled.
See [AGENTS.md](AGENTS.md) for the test policy.
