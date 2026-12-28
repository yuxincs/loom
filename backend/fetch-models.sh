#!/bin/sh
# Explicit one-time setup. The compiler and model workers never fetch weights.
set -eu
umask 077
here=$(cd "$(dirname "$0")" && pwd)
. "$here/fetch-weight.sh"
root=${LOOM_MODELS:-"$here/../models"}
case "${1:-}" in
    '') manifest="$here/internal/ocr/models.lock" ;;
    --search) manifest="$here/search-models.lock" ;;
    *) echo "usage: sh backend/fetch-models.sh [--search]" >&2; exit 2 ;;
esac

test -s "$manifest"
while read -r sha file url; do
    fetch_weight "$root" "$sha" "$file" "$url"
done < "$manifest"
