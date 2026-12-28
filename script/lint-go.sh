#!/bin/sh
# Check the server, the isolated fixture build and the shared E2E driver.
set -eu
cd "$(dirname "$0")/.."

format_loom_go() {
    find backend e2e \
        \( -name node_modules -o -name target -o -name dist -o -name bin \) -prune -o \
        -type f -name '*.go' -exec gofmt "$@" {} +
}
case "${1:-}" in
    --format) format_loom_go -w; exit ;;
    '') ;;
    *) echo "usage: sh script/lint-go.sh [--format]" >&2; exit 2 ;;
esac

unformatted=$(format_loom_go -l)
if [ -n "$unformatted" ]; then
    printf 'Run make fmt to format these files:\n%s\n' "$unformatted" >&2
    exit 1
fi

# Only inspect imports of Loom packages. The native runtime bindings and
# standard library own their implementations.
for tags in '' loomfixtures; do
    imports=$(go list -mod=readonly -tags "$tags" -f '{{range .Imports}}{{if eq . "unsafe"}}{{$.ImportPath}}{{end}}{{end}}' ./...)
    if [ -n "$imports" ]; then
        printf 'First-party Go code must not import unsafe:\n%s\n' "$imports" >&2
        exit 1
    fi
    go vet -mod=readonly -tags "$tags" ./...
done
