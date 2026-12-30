# Loom

## Commits

Commit each atomic change as soon as it is complete and verified, before
starting the next change. Include its implementation, related tests and
documentation in the same commit. Stage only the hunks that belong to it.

## Git privacy

- Keep private libraries, exports, OCR, queries, embeddings and credentials in ignored locations or outside the checkout. Use only synthetic test documents in Git.
- Keep all local benchmark code in `.eval/benchmarks/` and all reports, including aggregate results, in `.eval/results/`. Both are private. Production builds, setup scripts and tests must work without `.eval/`.
- Run `make privacy` (`node script/check-privacy.mjs --worktree`) before staging. Review and stage only intended paths. Never force-add private files. Run `node script/check-privacy.mjs --cached` to check the index when committing without the repository hook.

## API compatibility

- Keep the public client contract in `api/core.json`. Generate the web and iOS clients and public docs only from this file.
- Publish Core operations under `/api/v1/`. Keep the original unversioned `/api/` paths as server-side aliases during migration. Exercise both forms in the HTTP suite.
- Keep the private provider contract in `api/ai.json`. Mark the root and each operation `x-internal: true`. Validate it with `make check-api`. Never publish it under `/docs` or expose model routes from the backend.
- Preserve existing clients and providers when evolving either contract. Add compatible fields or operations and exercise existing wire formats in the HTTP suite. Version breaking changes separately and preserve the prior path through migration.

## Web frontend

Use strict TypeScript for the React app and Vite config in `frontend/`.
Import API functions and types from `api/generated/core.ts`. Keep UI state
types with the components that own them. Never use `any` in TypeScript,
including generated clients and tests. Use a specific type or narrow
`unknown` before use. Run `make lint-ts` and `make typecheck` for static
checks and `make test-web` for browser checks.

## Go backend

Load deployment settings only from `config.yaml` in the current working
directory or the library directory selected by `--dir DIR`.
Keep `backend/config.example.yaml` and the configuration reference in sync.
Use one config file per disposable library in the E2E suite.

Keep `backend/main.go` focused on the CLI and process lifecycle. Put backend
logic in [internal packages](backend/README.md#go-packages). Wire services in
`library`, handle HTTP transport in `httpapi`, and keep domain packages
independent of both. Exercise the backend through the existing E2E harness.

## End-to-end verification

Keep all tests in `e2e/` behind the Go harness. Do not add unit tests or
separate test runners. Use Go for the backend, the orchestrator in
`e2e/runner/`, HTTP tests and simulator management. Keep user actions in
`e2e/http/driver.go`, `e2e/web/driver.ts` (Playwright) and
`e2e/ios/Driver.swift` (XCUITest). The adapters take a business action
and return observations from the real client. Keep UI queries, gestures
and synchronization inside their platform adapters.
Keep benchmark-only dependencies out of the Go module. Keep first-party
Go code free of `unsafe` imports. Native ONNX bindings belong to the
production build. The `loomfixtures` tag must keep inference on loopback
and use only the synthetic responses provided by the driver.

- Use the root Makefile for development commands. `make setup` installs
  dependencies, `make build` builds the Go server and web assets, and
  `make api` regenerates clients and public docs. Keep model downloads explicit.
- Use `make fmt` to format Go and `make lint-go` to run the pinned
  golangci-lint on both production and `loomfixtures` builds. Use
  `make lint-fix` to apply automatic fixes and recheck both builds. Check file
  close errors before publishing writes, even when cleanup is deferred.
- Run `make test` from the repository root. The three clients run in parallel
  with independent temporary directories and servers. Keep each client's
  scenarios and regressions serial. All test targets invoke `go run ./e2e`.
  Use `make test-http`, `make test-web`, `make test-ios` or combine clients
  with `make test ARGS="--http --web"`. Run `make check` for the Go, TypeScript,
  private API, module and scenario checks. For private
  benchmark changes also run `sh .eval/benchmarks/lint-rust.sh`.
- Define each user journey once in `e2e/scenarios/<id>.json` using a name
  and steps with `input` and expected `output`. Reuse the existing actions.
  Adding a journey should only require adding its JSON file. Keep scenarios
  independent of each other's order. Every shared journey runs on all
  selected clients, without platform branches or skips.
- Add new actions to `e2e/runner/plan.go` and implement each in all three
  adapters. Only the runner in `e2e/runner/scenarios.go` compares expected
  outputs. Never send the answer key to the UI adapters or use API data
  in place of an observation from a UI. Avoid fixed IDs, fixed ports and
  sleeps for synchronization.
- Keep additional protocol and platform checks in `e2e/http/regressions/`,
  `e2e/web/regressions/` and `e2e/ios/Regressions.swift`. Reuse adapter
  helpers where possible.
- Validate with `make test-list` and run a scenario across all clients with
  `make test ARGS="--scenario ID"`. Use `ARGS=--scenarios-only` for the shared suite.
  See [the scenario guide](e2e/README.md) for actions and output fields.
- Start each target with an empty library on fresh loopback ports using
  the real Go backend and deterministic model fixtures. Declare the
  initial uploads once as `upload` steps in `e2e/scenarios/upload-library.json`
  with `"setup": true`. Each target uploads the synthetic PDFs and images from
  `e2e/testdata/` through its own client, even on a filtered run. Use IDs
  from actual uploads. Verify original bytes, OCR, readiness and complete
  chunk indexing before the next scenario. Fail on errors and timeouts.
  Only isolated HTTP regressions may seed a separate library directly.
- Keep the optional [search corpus](e2e/testdata/search/README.md) synthetic.
  Pair each original with its page-level Markdown and cite every relevant
  document in the group's `cases.json`. Base judgments on the documents,
  independently of search scores. Run `make test-search ARGS=--list`
  and `make test-search ARGS=--http` after changes. The runner derives
  the upload steps for this suite from all pairs, even on a filtered run.
- Never connect tests to a running deployment, tunnel, private machine,
  real document library or physical device. Use only disposable iPhone and
  iPad simulators. Keep private hostnames, accounts and paths out of Git.
- Exercise search, document retrieval, collections, images, metrics, refreshes,
  deletion and restart recovery. Use public endpoints for HTTP actions and
  assertions. Inspect disposable storage only for invariants the API cannot
  expose. Isolate destructive cases and preserve the shared corpus.
- Keep short retry deadlines in the disposable recovery library. Preserve
  production backoff and exercise the real timer across restarts.
- Store runtime libraries, uploads, generated images, model responses and
  logs in the client's temporary directory. Reap processes, delete created
  simulators and remove temporary directories on success, failure,
  interruption and failed setup.
- Store stable HTTP expectations in `e2e/http/regressions/snapshots/`
  as JSON in the existing `.snap` format.
  Preserve meaningful ordering and normalize only nondeterministic fields.
  Assert variable values explicitly. For intentional changes, run
  `INSTA_UPDATE=always make test-http`, review the diff, then run
  `make test-http` with updates disabled.
