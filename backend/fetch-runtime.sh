#!/bin/sh
# Fetch Microsoft's CPU runtime. Verify the archive before extracting one
# member, then check that member against the same digest used by the server.
set -eu
umask 077
here=$(cd "$(dirname "$0")" && pwd)
. "$here/fetch-weight.sh"
root=${LOOM_MODELS:-"$here/../models"}
if [ -n "${LOOM_ONNXRUNTIME:-}" ]; then
    test -f "$LOOM_ONNXRUNTIME" || { echo 'Missing LOOM_ONNXRUNTIME file' >&2; exit 1; }
    exit 0
fi

case "$(uname -s)/$(uname -m)" in
    Darwin/arm64) target=darwin/arm64 ;;
    Linux/x86_64) target=linux/amd64 ;;
    Linux/aarch64|Linux/arm64) target=linux/arm64 ;;
    *) echo 'Set LOOM_ONNXRUNTIME to a compatible ONNX Runtime library' >&2; exit 1 ;;
esac

while read -r platform lib sha archive_sha url; do
    [ "$platform" = "$target" ] || continue
    dir="$root/lib"
    if [ -f "$dir/$lib" ]; then
        printf '%s  %s\n' "$sha" "$dir/$lib" | shasum -a 256 -c -
        exit
    fi
    mkdir -p "$dir"
    stage=$(mktemp -d "$dir/.runtime.XXXXXXXX")
    trap 'rm -rf -- "$stage"' EXIT
    trap 'exit 1' HUP INT TERM
    asset=${url##*/}
    fetch_weight "$stage" "$archive_sha" "$asset" "$url"
    tar -xzOf "$stage/$asset" "${asset%.tgz}/lib/$lib" > "$stage/$lib"
    printf '%s  %s\n' "$sha" "$stage/$lib" | shasum -a 256 -c -
    chmod 700 "$stage/$lib"
    mv "$stage/$lib" "$dir/$lib"
    exit 0
done < "$here/internal/ocr/runtime.lock"
echo "Missing runtime pin for $target" >&2
exit 1
