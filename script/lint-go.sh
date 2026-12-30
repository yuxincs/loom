#!/bin/sh
# Check the server, the isolated fixture build and the shared E2E driver.
set -eu
cd "$(dirname "$0")/.."

version=v2.16.0
bin="$PWD/.cache/tools/golangci-lint/$version"
lint="$bin/golangci-lint"

install_golangci_lint() {
    if [ ! -x "$lint" ]; then
        GOBIN="$bin" go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$version"
    fi
}

# Include platform-specific files even when the host build excludes them.
format_loom_go() {
    find assets_*.go backend e2e \
        \( -name node_modules -o -name target -o -name dist -o -name bin \) -prune -o \
        -type f -name '*.go' -exec gofmt "$@" {} +
}

lint_loom_go() {
    "$lint" run --config .golangci.yml "$@" ./...
    "$lint" run --config .golangci.yml --build-tags loomfixtures "$@" ./...
}

case "${1:-}" in
    --install) install_golangci_lint; exit ;;
    --format) format_loom_go -w; exit ;;
    --fix|'') ;;
    *) echo "usage: sh script/lint-go.sh [--install|--format|--fix]" >&2; exit 2 ;;
esac

install_golangci_lint
"$lint" config verify --config .golangci.yml
if [ "${1:-}" = --fix ]; then
    # Finish both fix passes before reporting issues that need manual changes.
    lint_loom_go --fix --issues-exit-code=0 >/dev/null
    format_loom_go -w
else
    unformatted=$(format_loom_go -l)
    if [ -n "$unformatted" ]; then
        printf 'Run make fmt to format these files:\n%s\n' "$unformatted" >&2
        exit 1
    fi
fi
lint_loom_go
