#!/bin/sh
# Check the server and isolated test build.
set -eu
cd "$(dirname "$0")/.."
cargo clippy --locked --all-targets --manifest-path backend/Cargo.toml -- -F unsafe-code
cargo clippy --locked --all-targets --manifest-path backend/Cargo.toml \
    --target-dir backend/target/fixtures --no-default-features --features test-fixtures \
    -- -F unsafe-code
