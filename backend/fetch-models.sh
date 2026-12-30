#!/bin/sh
# Explicit one-time setup. The compiler and model workers never fetch weights.
set -eu
umask 077
here=$(cd "$(dirname "$0")" && pwd)
. "$here/fetch-weight.sh"
manifest="$here/internal/ocr/models.lock"
if [ "${1:-}" = "--search" ]; then
    manifest="$here/search-models.lock"
    shift
fi
root=${1:-"$here/../models"}
if [ "$#" -gt 1 ] || [ "${root#-}" != "$root" ]; then
    echo "usage: sh backend/fetch-models.sh [--search] [DIRECTORY]" >&2
    exit 2
fi

test -s "$manifest"
while read -r sha file url; do
    fetch_weight "$root" "$sha" "$file" "$url"
done < "$manifest"
