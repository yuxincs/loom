# Loom

## Git privacy

- Keep private libraries, exports, OCR, queries, embeddings and credentials in ignored locations or outside the checkout. Use only synthetic test documents in Git.
- Keep all local benchmark code in `.eval/benchmarks/` and all reports, including aggregate results, in `.eval/results/`. Both are private. Production builds, setup scripts and tests must work without `.eval/`.
- Run `node script/check-privacy.mjs --worktree` before staging. Review and stage only intended paths. Never force-add private files. Run `node script/check-privacy.mjs --cached` to check the index when committing without the repository hook.

## API compatibility

- Keep the public client contract in `api/core.json`. Generate the web and iOS clients and public docs only from this file.
- Publish Core operations under `/api/v1/`. Keep the original unversioned `/api/` paths as server-side aliases during migration. Exercise both forms in the serial Rust suite.
- Keep the private provider contract in `api/ai.json`. Mark the root and each operation `x-internal: true`. Validate it with `npm --prefix api run check:private`. Never publish it under `/docs` or expose model routes from the backend.
- Preserve existing clients and providers when evolving either contract. Add compatible fields or operations and exercise existing wire formats in the serial Rust suite. Version breaking changes separately and preserve the prior path through migration.

## Backend verification

Write backend code and tests in Rust. The server and its end-to-end tests live
in `backend/`. Keep benchmark-only dependencies out of the server manifest.
Keep `unsafe_code = "forbid"` under `[lints.rust]` in every first-party Cargo
manifest and `#![forbid(unsafe_code)]` in standalone Rust programs. Run
`sh script/lint-rust.sh` to lint the server and isolated fixture build.
For local benchmark changes, also run `sh .eval/benchmarks/lint-rust.sh`.
Use end-to-end tests for backend behavior. Do not add unit tests.
Run `cargo backend-test` from the repository root. Keep the tests serial.

- Build and start the actual Rust backend on fresh loopback ports. Use only
  the suite's deterministic model fixtures. Never connect the tests to a
  running deployment, a tunnel or a private machine. Do not add remote test
  modes or include private hostnames, accounts or machine paths in the repo.
- Use the synthetic files in `backend/tests/backend/fixtures/`. Upload the
  entire corpus via the public API during setup. Wait for every document to be ready
  and every chunk to be embedded before any checks run. Fail on a processing
  error or timeout.
- Use public HTTP endpoints for actions and assertions. Exercise search,
  document retrieval, collections, images, metrics, refreshes, deletion and
  restart recovery. Inspect the temporary database or disk for storage
  invariants that the API cannot expose. Keep destructive scenarios isolated.
- Use short retry deadlines in the disposable recovery library. Keep production
  backoff unchanged and exercise the real timer across restarts.
- Store all runtime libraries, uploads, generated images, model responses and
  logs in a disposable directory. Reap child processes and remove it on
  success, failure, interruption and failed setup. Never use the development
  library, Paperless data or real user documents as test fixtures.
- Check stable expected results into `backend/tests/backend/snapshots/` with
  `insta`. Keep meaningful result ordering, normalize only
  nondeterministic fields, and test variable values with explicit assertions.
  For an intentional change, run `INSTA_UPDATE=always cargo backend-test`,
  review the expected output, then rerun the suite without regeneration.
