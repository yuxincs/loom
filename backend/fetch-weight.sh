#!/bin/sh
# fetch_weight ROOT SHA256 FILE URL. Scope temporary files and traps to one pin.
fetch_weight() (
    sha=$2
    file=$3
    url=$4
    path="$1/$file"
    if [ -f "$path" ]; then
        printf '%s  %s\n' "$sha" "$path" | shasum -a 256 -c -
        exit
    fi
    mkdir -p "$(dirname "$path")"
    part=$(mktemp "$path.XXXXXXXX")
    trap 'rm -f -- "$part"' EXIT
    trap 'exit 1' HUP INT TERM
    echo "Fetching $file"
    curl -q --fail --silent --show-error --location --proto '=https' \
        --connect-timeout 30 --retry 3 --output "$part" -- "$url" || exit 1
    printf '%s  %s\n' "$sha" "$part" | shasum -a 256 -c - || exit 1
    mv "$part" "$path"
    trap - EXIT
)
