# Loom backend

Run the [development setup](../README.md#development) from the repository root.
One Go process owns the library, SQLite, page processing, search, jobs and HTTP
listeners. The model servers are independent. Loom starts no model daemon.

## Go packages

[main.go](main.go) selects the command. [library](internal/library) opens the
database, connects the services, and starts and stops the workers. All backend
packages are under [internal/](internal/), so the web, iOS and E2E clients use
the same HTTP contract.

| Responsibility | Packages |
| --- | --- |
| Library configuration and path resolution | [config](internal/config) |
| Listeners, authentication and request handling | [httpapi](internal/httpapi) and [device](internal/device) |
| Uploads, reads, edits, merges and deletion | [document](internal/document), [duplicates](internal/duplicates) and [collections](internal/collections) |
| Durable jobs and OCR publication | [ingest](internal/ingest), [refresh](internal/refresh) and [processing](internal/processing) |
| Workflow rules, event delivery and HTTP signing | [workflow](internal/workflow) and [webhook](internal/webhook) |
| PDF and image handling, layout and page boundaries | [media](internal/media), [ocr](internal/ocr), [figure](internal/figure) and [pages](internal/pages) |
| SQLite transactions and file ownership | [db](internal/db), [files](internal/files) and [images](internal/images) |
| Text splitting, embedding storage and retrieval | [chunk](internal/chunk), [index](internal/index), [vector](internal/vector) and [search](internal/search) |
| Provider requests, titles and model selection | [inference](internal/inference), [metadata](internal/metadata) and [settings](internal/settings) |

For example, an upload enters through `httpapi`. The `document` service reserves
the file and commits the document and its ingest job together. The `ingest`
worker can then resume processing after a restart. It shares the same OCR and
figure storage path with `refresh`.

## Two contracts

| Contract | Caller | Server | Compatibility target |
| --- | --- | --- | --- |
| [api/core.json](../api/core.json) | Web, iPhone and iPad | Loom | `/api/v1` with aliases for existing clients |
| [api/ai.json](../api/ai.json) | Loom | Model providers | Version 1.3 supports the earlier 1.2 provider and 1.1 document protocols |

Core publishes every operation under `/api/v1` on both listeners. The URL
version identifies the route family. OpenAPI `info.version` tracks revisions
of the contract. Both `/api/v1/…` and `/api/…` use the same handlers,
authentication and upload receipts without redirects. Provider URLs keep
their own `/v1` prefix. The browser documentation stays at `/docs/`.

Revision 4.0.0 moves [document search](../README.md#search) to
`POST /api/v1/documents/search`. Upgrade Core and both clients together.
GET now only browses the library. Both path prefixes reject the old
`q` and `semantic` query parameters to keep searches out of URLs.

Keep changes additive on both sides. Preserve existing operation IDs, paths,
request defaults, response fields and meanings. New client inputs must be
optional. Providers may add response fields. A breaking change needs a distinct
version or an explicitly selected protocol, with the old one supported during
migration. Changing a model alias or a deployment address requires no client
update.

The private specification uses `x-internal: true` on the root and each
operation. OpenAPI standardizes the [extension mechanism](https://spec.openapis.org/oas/latest.html#specification-extensions).
[Redocly](https://redocly.com/docs/cli/decorators/remove-x-internal) is one tool
that understands this convention. Anyone with repository access can read the
file. Publication is controlled separately. [The public build](../api/public.mjs)
accepts only local references and public `/api/v1/` paths in `core.json`. The web
server allowlists public docs assets. Neither listener provides a model API.

Run `make api` for public docs and clients, `make check-api` for the private
specification and examples, and `make test-http` for HTTP behavior with
disposable local fixtures.
The checks exercise old requests, mixed providers, credential isolation, crash
recovery, embedding migration and exclusion of stale private docs.

## Upload webhooks

Loom can send an HTTP POST when a new upload commits. The
[client API](../api/core.json) supports workflow rules since Core 4.1
and receiver URLs supplied through the web app since Core 4.2.

### Configure destinations

In the local web app, open **Workflows → New workflow**. Supply the name,
webhook URL and optional signing secret in the same form. The receiver
belongs to the workflow and works as soon as you save it. Deleting the
workflow also deletes its stored receiver and queued events.

Use HTTPS outside a literal loopback IP address. Loom rejects addresses
with embedded credentials or fragments, ignores proxy environment variables
and never follows redirects. Use a separate signing secret for each receiver.

Loom encrypts the complete URL and optional secret together in SQLite using
AES-256-GCM. The first saved receiver creates a random, owner-only
`webhook.key` in the library directory. Back it up securely. The key protects
credentials in a database copy, and anyone with both files can decrypt them.
If the key is missing or unreadable at startup, affected workflows hold
queued events and skip new uploads. Restore the matching key with mode
`0600` and restart Loom to resume them.

### Reconnect a Core 4.1 workflow

Core 4.1 stored only a fingerprint of each URL in the library. These rules
hold queued deliveries and skip new uploads until you edit them in
**Workflows**. Enter the original URL and any signing secret to keep the
queue. Saving a different URL discards pending and failed deliveries.

### Create a workflow

For example, replace the sample URL with your receiver and send this request
to the local server.

```sh
curl -X POST http://127.0.0.1:8020/api/v1/workflows \
  -H 'Content-Type: application/json' \
  -d '{"name":"Notify archive","trigger":"document.uploaded","action":{"type":"webhook","url":"https://hooks.example.org/loom"},"enabled":true}'
```

Only the trusted loopback listener without a device token accepts `action.url`
or `action.secret`. Devices can edit a rule by sending its current
`action.target` to retain the receiver. Responses show the receiver's host
and signing status. The full address and signing secret are write-only.

On update, send the current `action.target` to preserve the receiver.
Omit `action.secret` to keep its signing key,
provide a new key to rotate it, or send an empty string to disable signing.
To replace a receiver, supply `action.url` instead of `action.target`.
A URL without a secret always configures unsigned delivery.

| Operation | Effect |
| --- | --- |
| `GET /api/v1/workflows` | Lists rules with receiver status, pending and failed counts, and last successful delivery. |
| `POST /api/v1/workflows` | Creates a rule for future uploads. Each name and each trigger, action and destination combination must be unique. |
| `PUT /api/v1/workflows/{id}` | Replaces the rule. Setting `enabled` to false holds pending deliveries and skips subsequent uploads until reenabled. |
| `POST /api/v1/workflows/{id}/retry` | Reschedules failed deliveries for an enabled, available rule. No body is needed. |
| `DELETE /api/v1/workflows/{id}` | Deletes the workflow and all its queued and failed deliveries. |

Changing the receiver URL discards deliveries for the old address. Changing
only the signing secret preserves the queue. Deleting a document removes
its deliveries. Requests already in flight may still arrive.

### Receive an event

Each enabled, available rule gets one durable delivery in the transaction
that accepts a new multipart upload. Delivery begins after commit,
independently of OCR and indexing. Loom sends one request at a time per
workflow and can deliver to different receivers concurrently. An example body follows.

```json
{
  "id": "12345678-1234-4321-8321-123456789abc",
  "type": "document.uploaded",
  "occurred_at": "2026-01-05T14:03:00Z",
  "workflow_id": 1,
  "document": { "id": 42, "mime": "application/pdf", "pages": 3 }
}
```

Treat delivery as **at least once**. Deduplicate on the event `id` before
causing any side effect. Both `X-Loom-Delivery` and `Idempotency-Key` carry
this ID. `X-Loom-Event` carries the event type. The JSON bytes and ID stay
the same across restarts and manual retries.

When a secret is configured, verify `X-Loom-Signature` before processing
the message. It contains `sha256=` followed by the lowercase hexadecimal
HMAC-SHA256 of the ASCII `X-Loom-Timestamp` header, a literal `.` and the
unchanged body bytes, using the UTF-8 signing secret. Compare the MAC in
constant time. The timestamp is Unix seconds for this attempt. A receiver
can reject stale attempts independently of the original `occurred_at`.

Return a 2xx status to acknowledge receipt. Each attempt has a 10-second
timeout. Network errors, 408, 425, 429 and 5xx responses retry after 1 second,
5 seconds, 30 seconds, 2 minutes and 10 minutes. Other responses and exhausted
retries mark the delivery failed for manual retry. A successful acknowledgment
removes the queued payload. A crash before that commit can repeat the request.

## Library configuration

Run `loom` from the library directory or use `loom --dir DIR` from elsewhere.
The server and all administrative commands read `config.yaml` once at startup
from the selected directory. For example, `loom device list` uses the current
directory. To select a different library, put `--dir DIR` before `device`,
`refresh` or `import-images`.
Loom ignores environment variables for deployment settings.

The server creates missing library directories with mode `0700`. If
`config.yaml` is missing, Loom writes the [embedded defaults](config.example.yaml)
with mode `0600` and continues startup. Administrative commands also restore
a missing configuration in an existing library. They require a database.

Loom leaves existing files untouched. Use `{}` for built-in defaults. An
empty file, unknown fields, duplicate keys or multiple YAML documents fail
startup. Keep the file private because it may contain bearer tokens. Relative
paths resolve against `DIR`. Restart the server to pick up edits.

| Key | Purpose |
| --- | --- |
| `bind` | Loopback web and API listener, default `127.0.0.1:8020`. |
| `https` | Optional [device listener](../README.md#device-access). Supply `bind`, `cert` and `key` together. |
| `models_dir` | Local [scan models](#scan-processing), default `DIR/models`. |
| `onnx_runtime` | Optional path to a compatible shared library. |
| `import_dir` | Optional [snapshot directory](../README.md#backend) to import on startup. |
| `refresh` | Optional [bulk OCR settings](../README.md#refresh-existing-ocr). Both `resume` and `defer` default to false. A legacy loopback `port` enables resume. |
| `inference` | Shared provider settings and per-role defaults. |

## Provider configuration

In `config.yaml`, `inference.url` defaults to `http://127.0.0.1:8080/v1`.
Supply the full API base including any reverse-proxy prefix and `/v1`.
A trailing slash is optional. Loom appends the relative paths below.
Each provider needs to implement only the roles assigned to it. Under
each role, set `url` to override the shared base and `model` to select a
different alias.

| Role | YAML section | Default model | Request |
| --- | --- | --- | --- |
| OCR | `inference.ocr` | `minicpm-ocr` | `POST chat/completions` with a PNG data URL and a region-specific prompt |
| Title | `inference.metadata` | `""` for local title extraction | `POST chat/completions` with OCR text and a JSON Schema for a title |
| Embeddings | `inference.embedding` | `qwen3-embedding-0.6b` | `POST embeddings` with one query or passage and `encoding_format=float` |
| Reranking | `inference.rerank` | `bge-reranker-v2-m3` | `POST rerank` with a query and up to 50 search candidates |

All providers must be trusted with the inputs they receive. The OCR server can
receive an entire rasterized page when layout detection finds no regions.
The optional title server receives up to 12,000 UTF-8 bytes of trimmed OCR.
Loom keeps up to 4,096 bytes intact. Between that and 12,000 bytes, it only
filters documents with recurring blocks. For longer documents the
[passage selector](internal/metadata/passages.go) always scans the full transcript.
It prioritizes headings, issuer and subject cues and labeled dates, discounts
recurring boilerplate, and marks gaps between source-ordered passages with
`[…]`. This runs locally before indexing without extra model calls. The
complete OCR remains available for viewing, search and indexing.
Embedding and reranking servers receive document text and search queries.
Smart matching sends collection descriptions and
candidate passages to the reranker. User-supplied upload titles take precedence.

Use HTTPS outside a trusted loopback setup. `inference.api_key` is an
optional bearer token for roles using the shared URL. A role with its own
`url` never inherits that key. Set `api_key` within a role to supply a
separate token. Set `api_key: ""` to suppress authorization for that role.
Loom rejects credentials, queries and fragments in base URLs. It ignores
ambient proxy settings, refuses HTTP redirects and never retries against
a different provider automatically.
For failed HTTP calls, Core keeps the numeric status or a failure category
such as a timeout. Logs and CLI diagnostics omit provider URLs, HTTP reason
phrases and error response bodies.

### Model settings

`GET /api/v1/settings/models` returns `effective` (the active selections),
`overrides` (the choices saved in this library) and `legacy_roles` (roles
whose provider selects the model). The endpoint uses the same device
authorization as the rest of the [public API](../api/core.json).

Use `PUT /api/v1/settings/models` to **replace the entire set of overrides**.
To change one role, edit that field in the returned `overrides` object
and send the object back. Omitted roles use the deployment defaults.
Sending `{}` clears all overrides. The response has the same shape as GET.

For example, with the providers configured to serve these aliases, use
the following requests on the loopback listener.

```sh
curl -fsS http://127.0.0.1:8020/api/v1/settings/models
curl -fsS -X PUT http://127.0.0.1:8020/api/v1/settings/models \
  -H 'Content-Type: application/json' \
  -d '{
    "ocr": "minicpm-ocr",
    "metadata": "qwen3:4b",
    "embedding": {"model": "qwen3-embedding-0.6b", "dimensions": 1024},
    "rerank": {"model": "bge-reranker-v2-m3", "score": "logit"}
  }'
```

Loom validates and saves the selections in `model_settings` in the library's
`loom.sqlite`. A successful save takes effect for new work and survives a
restart. Model availability is checked when that provider is used. Install
or serve the weights separately. URLs, credentials, OCR concurrency and the
local layout and orientation models stay under deployment control.

Each search keeps the model choices it started with. When a selection
changes, Loom cancels superseded background embedding and collection
requests. Workers resume pending jobs from SQLite without waiting for
the old provider to time out.

- OCR uses a single model across each PDF. Resuming a partially recognized
  PDF after changing the OCR model discards incompatible sections. Published
  OCR text and titles stay as they are until reprocessing. An empty
  `metadata` string selects local title extraction.
- For embeddings, `model` selects the provider alias. With the deployment
  alias, omitted parameters inherit its settings. For a different alias,
  Loom derives fresh [embedding defaults](#embedding-identity).
  Set `dimensions`, `identity`, `query_prefix` and `passage_prefix` as needed.
  The API field `identity` corresponds to `inference.embedding.id` in YAML.
  The effective `model_id` includes any passage-prefix digest. Only changes to
  that ID or width queue incompatible chunks. Changing the query prefix alone
  reuses the index. Check `pending_chunks` in `GET /api/v1/metrics` for progress.
- Set `rerank.score` to `logit` or `probability` to match the provider.
  An omitted score uses the deployment setting. `{"rerank":{"model":""}}`
  disables reranking and pauses smart collection matching. Re-enabling it
  resumes pending comparisons. Completed memberships are preserved.
- Omit roles in `legacy_roles` when saving. Switching back to a legacy
  endpoint temporarily ignores an existing override for that role.

### Example with llama.cpp and Ollama

Use [llama.cpp](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md)
for MiniCPM, Qwen3-Embedding-0.6B and BGE. Run
`make search-models` once to install or verify just the
two search GGUFs, both Q8_0. Install MiniCPM and its projector separately.
Adjust their file names to match your installation. Start each server
in its own terminal.

```sh
llama-server --host 127.0.0.1 --port 8080 \
  --model models/MiniCPM-OCR-1_0-Q8_0.gguf \
  --mmproj models/mmproj-model-f16-4x.gguf --alias minicpm-ocr \
  --parallel 1 --ctx-size 24576 --jinja --reasoning off

sh backend/run-embedding.sh

sh backend/run-reranker.sh
```

The [embedding launcher](run-embedding.sh) serves the [pinned Qwen3 model](search-models.lock)
on port 8081 with last-token pooling, one slot and a 4,096-token context.
Each normalized float32 vector occupies 4 KiB. Both launchers accept three
optional positional arguments in order — the local GGUF path, the port and
the path to `llama-server`. They default to weights in the repository's
`models/` directory and the `llama-server` executable on your search path.

The [BGE launcher](run-reranker.sh) starts a loopback-only process on port
8082 using `--parallel 25 --ctx-size 25600 --batch-size 8192 --ubatch-size 8192`.
With the [pinned GGUF](search-models.lock) and llama.cpp b11901, the server
scores a 50-document request in two passes.
The launcher requires local weights. Set `inference.rerank.score` to `logit`
for this BGE model. Restart an independently managed llama.cpp service with
these settings to apply the slot count.

MiniCPM requires the matching [vision projector](https://github.com/OpenBMB/MiniCPM-OCR/blob/main/docs/llamacpp_deploy.md).
Allow context for image tokens and up to 8,192 output tokens per request,
or 16,384 for a retry. Increase `inference.ocr.concurrency` from its default of
one only when the server has enough parallel slots and context per slot.
The allowed range is 1–64.

With [Ollama's compatible API](https://docs.ollama.com/api/openai-compatibility)
running on port 11434, install a chat model supporting structured output and
[Qwen3 Embedding 4B](https://ollama.com/library/qwen3-embedding:4b). This
example uses Ollama for titles and embeddings. The reranker must implement
the separate Jina-style `/v1/rerank` operation. Replace the `inference`
section in `config.yaml` and restart Loom.

```yaml
inference:
  url: http://127.0.0.1:8080/v1
  metadata:
    url: http://127.0.0.1:11434/v1
    model: qwen3:4b
  embedding:
    url: http://127.0.0.1:11434/v1
    model: qwen3-embedding:4b
    dimensions: 2560
  rerank:
    url: http://127.0.0.1:8082/v1
    score: logit
```

For the three llama.cpp servers above, use the defaults for OCR and local
titles and set the search endpoints and score scale.

```yaml
inference:
  embedding:
    url: http://127.0.0.1:8081/v1
  rerank:
    url: http://127.0.0.1:8082/v1
    score: logit
```

Relevance search sends the first 50 documents or all available matches in
one request. The legacy profile uses batches of at most ten. If a standard
provider rejects a larger request with HTTP 400, 413 or 422, Loom tries
batches of ten on the same provider. A successful retry sets that limit until
restart or a reranker change. All batches share the search deadline. Loom sorts the
entire pool once, then returns the requested range. On any incomplete
result it keeps the original retrieval order. Smart collection matching
continues to send up to ten longer passages per request.

For a nonempty query, the [server budget](internal/httpapi/server.go) starts
before device authentication. Query embedding can use the first 1,300 ms.
Loom falls back to BM25 when that time expires. Database retrieval and
reranking must finish within 1,600 ms of the same start. If the database
cannot supply a result, the server can return HTTP 503. The remaining
400 ms of the two-second target cover client debounce, transfer and display.
Network and client delays can exceed this allowance. Empty library browsing,
document indexing and smart collection matching keep their independent limits.

Both [provider formats](../api/ai.json) limit each candidate to 1,500
characters. The [local BGE launcher](run-reranker.sh) also limits each
query and candidate pair to 1,024 tokens including model separators.
Search currently sends the title and up to 220 characters of preview text.

The reranker returns one `relevance_score` per original zero-based index.
On llama.cpp b11901 the BGE and Jina GGUFs return raw logits.
The examples above set `inference.rerank.score` to `logit` for BGE.
Qwen3-Reranker-0.6B returns probabilities and uses the default
`probability`. An out-of-range probability makes Loom reject
the response and fall back to fused search results.

Loom converts probabilities to logits for the smart collection threshold of
−3.75. Recheck the threshold when changing models. Set
`model: ""` under `inference.rerank` to disable reranking. Search keeps
the combined BM25 and vector order. Smart matching jobs remain pending
until a reranker is available. Search falls back to BM25 if it cannot
embed a query.

## Migrating an existing installation

Create `config.yaml` in the existing library directory. Copy the old
provider settings into the file before starting the new binary. To use
the legacy document protocol for all roles, set `inference.legacy_url`
to the old server root **without** `/v1` and omit `inference.url` and
all role URLs. This mode requires no local layout weights.

```yaml
inference:
  legacy_url: http://127.0.0.1:8021
```

Loom calls the original `/v1/ocr` with a complete file, accepts JSON or a
`multipart/mixed` manifest with hashed PNG attachments, and supports
`/v1/title`, `/v1/embeddings/model`, `/v1/embeddings` and `/v1/rerank` with the
old request and response shapes. The old reranker returns raw `score` values.
Compatibility is outbound. Applications calling an old model server directly
must continue using that server until migrated.

1. Keep the legacy root and set `url` under one role at a time.
   An override always uses the standard protocol. Set both `model` and
   `url` under `inference.metadata` to supersede the title included by legacy OCR.
2. Before switching OCR, run `make models DIR=/path/to/library` for
   [local scan processing](#scan-processing).
   Check model identity and vector width before changing embeddings.
3. After all roles have moved, remove `inference.legacy_url`. If both shared
   URLs exist, `inference.url` wins. Restart Loom with the same `--dir`.
   Existing originals and transcripts stay in place. Changing providers alone
   does not schedule a bulk OCR refresh.

`refresh.port` retains the legacy loopback OCR override for supervised
refreshes. Use `resume: true` under `refresh` without the port to resume a
[bulk refresh](../README.md#refresh-existing-ocr) using configured providers.

## Embedding identity

`inference.embedding.model` selects the provider alias. A response that declares
a model must echo this alias. `inference.embedding.dimensions` sets the expected
width. The default `qwen3-embedding-0.6b` and `qwen3-embedding:0.6b` use
1,024 dimensions. Other aliases keep the previous 2,560 default for
compatibility. Specify the width explicitly for other models. Each response
must contain one finite, nonzero vector at index zero. Loom normalizes it
to unit length before indexing or search.

`inference.embedding.id` identifies the stored vector space. Set it to a stable,
human-readable name that includes the checkpoint revision, pooling and
normalization, especially if a server can swap weights behind an alias.
For example, use `qwen3-embedding-0.6b/q8_0/revision-2/last-l2-v1`. Matching
dimensions alone do not make models interchangeable. Reuse an old ID only
for identical weights and preprocessing. The legacy profile discovers its
ID and width from the old server.

- The default ID is the model alias plus `/last-l2-v1` for aliases containing
  `qwen3-embedding`, otherwise `/l2-v1`. The default search index uses
  `qwen3-embedding-0.6b/last-l2-v1`.
- `inference.embedding.query_prefix` defaults to the retrieval instruction in
  [config.go](internal/inference/config.go) for Qwen3 Embedding, otherwise empty.
  Changing a query prefix does not rebuild stored passages.
- `inference.embedding.passage_prefix` defaults to empty. A nonempty prefix adds
  its SHA-256 digest to the stored ID, even with an explicit ID override.

A model or width change queues only incompatible chunks. Each old vector
retains its actual identity until Loom validates and stores its replacement.
Switching back reuses all still-compatible vectors. Changes to OCR or page
order reuse exact matching passage inputs. Deleted chunks take their pending
jobs with them. A replacement never rewrites the original document.

### Reusing an existing index with another provider

SQLite stores the ID in `document_chunks.model` next to each vector. The
following query shows which embeddings are present, including a partial rebuild.
Each vector component occupies four bytes.

```sql
SELECT model, length(vector) / 4 AS dimensions, count(*) AS chunks
FROM document_chunks
WHERE vector IS NOT NULL
GROUP BY model, length(vector);
```

The previous Loom server used `Qwen3-Embedding-4B@<GGUF SHA-256>/last-l2-v1`.
The standard provider default derives the ID from the configured alias, which
can differ even for identical weights. When serving the same GGUF with the
same tokenization, passage input, last-token pooling and L2 normalization,
set `model: qwen3-embedding-4b` and `dimensions: 2560` under
`inference.embedding`. Set `id` there to the full existing ID.
Changing the endpoint alone requires no rebuild. For the new 0.6B launcher,
remove any 4B overrides. Loom replaces incompatible vectors in the background
without running OCR or title generation. BM25 covers the whole library
while the new vectors arrive.

## Scan processing

`make models DIR=/path/to/library` verifies the SHA-256 pins in [models.lock](internal/ocr/models.lock)
and [runtime.lock](internal/ocr/runtime.lock), then installs PP-LCNet and
PP-DocLayoutV4 in `DIR/models/` and the CPU runtime in `DIR/models/lib/`.
`DIR` defaults to the current directory. If a `.loom/` library already uses
weights in the parent directory, keep `models_dir: ../models`. To install elsewhere, run
both commands below and set `models_dir` to the same location.

```sh
sh backend/fetch-models.sh DIRECTORY
sh backend/fetch-runtime.sh DIRECTORY
```

The [runtime installer](fetch-runtime.sh) supports Apple Silicon and Linux
on amd64 or arm64. To use your own compatible shared library, set
`onnx_runtime` to its path and skip the runtime download. The installer
accepts a second argument to verify the file exists. Use
`sh backend/fetch-models.sh --search DIRECTORY` for optional search
weights. Other model weights live on the providers. The backend uses the
Microsoft Go bindings with cgo and opens both local sessions on first use.
Neither compilation nor server startup downloads the runtime or models.

Loom follows the [MiniCPM document parsing workflow](https://github.com/OpenBMB/MiniCPM-OCR/blob/main/docs/minicpm_ocr_1dot0_en.md#document-parsing-workflow).
It rasterizes PDFs at 144 dpi, applies quarter-turn orientation and local
deskew, detects regions and reading order, then requests text, table, chart,
formula or seal recognition. It stores figures locally and assembles Markdown
and Unicode page ranges in page order. Marginal headers and footers are
omitted. Loom uses rectangular bounds around detections and keeps tables on
their original pages. It converts simple OTSL grids to pipe tables, preserves
merged cells as escaped HTML and retries malformed tables as text. This can produce
different Markdown from the Python SDK.
