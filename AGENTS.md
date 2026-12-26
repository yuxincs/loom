# Loom

## Git privacy

- Keep private libraries, exports, OCR, queries, embeddings and credentials in ignored locations or outside the checkout. Use only synthetic test documents in Git.
- Keep all local benchmark code in `.eval/benchmarks/` and all reports, including aggregate results, in `.eval/results/`. Both are private. Production builds, setup scripts and tests must work without `.eval/`.
- Run `node script/check-privacy.mjs --worktree` before staging. Review and stage only intended paths. Never force-add private files. Run `node script/check-privacy.mjs --cached` to check the index when committing without the repository hook.

## API compatibility

- Keep the public client contract in `api/core.json`. Generate the web and iOS clients and public docs only from this file.
- Publish Core operations under `/api/v1/`. Keep the original unversioned `/api/` paths as server-side aliases during migration. Exercise both forms in the HTTP suite.
- Keep the private provider contract in `api/ai.json`. Mark the root and each operation `x-internal: true`. Validate it with `npm --prefix api run check:private`. Never publish it under `/docs` or expose model routes from the backend.
- Preserve existing clients and providers when evolving either contract. Add compatible fields or operations and exercise existing wire formats in the HTTP suite. Version breaking changes separately and preserve the prior path through migration.

## End-to-end verification

Keep all tests in `e2e/` behind the Rust harness. Do not add unit tests or
separate test runners. Write backend code and HTTP tests in Rust. Use
Playwright with TypeScript for web and XCUITest with Swift for iOS.
Keep benchmark-only dependencies out of the server manifest. Keep
`unsafe_code = "forbid"` under `[lints.rust]` in every first-party Cargo
manifest and `#![forbid(unsafe_code)]` in standalone Rust programs.

- Run `cargo e2e` from the repository root. The three clients run in parallel
  with independent temporary directories and servers. Keep each client's
  scenarios and regressions serial. Select clients with `--http`, `--web`
  and `--ios`, individually or together. Run `sh script/lint-rust.sh` for
  Rust and `npm --prefix e2e/web run typecheck` for TypeScript. For private
  benchmark changes also run `sh .eval/benchmarks/lint-rust.sh`.
- Define shared user journeys once in `e2e/scenarios.json`. Implement actions
  in the HTTP, web and iOS drivers. Exercise real UI controls for user actions.
  Keep protocol, platform and failure cases in the relevant client directory.
  Avoid fixed IDs, fixed ports and sleeps for synchronization.
- Start the actual Rust backend on fresh loopback ports with deterministic
  model fixtures. Upload all synthetic documents from `e2e/testdata/` via the
  public API. Before running checks, wait until every document is ready and
  every chunk is embedded. Fail on processing errors and timeouts.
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
- Store stable HTTP expectations in `e2e/http/snapshots/` with `insta`.
  Preserve meaningful ordering and normalize only nondeterministic fields.
  Assert variable values explicitly. For intentional changes, run
  `INSTA_UPDATE=always cargo e2e --http`, review the diff, then run
  `cargo e2e --http` with updates disabled.
