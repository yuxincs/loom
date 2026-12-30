#!/bin/sh
# Serve Loom's default embedding model locally, with one request per slot.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
if [ "$#" -gt 3 ]; then
    echo "usage: sh backend/run-embedding.sh [GGUF [PORT [LLAMA_SERVER]]]" >&2
    exit 2
fi
weights=${1:-"$here/../models/embedding-eval/qwen3-0.6b.gguf"}
if [ ! -r "$weights" ]; then
    echo "Install the default weights with sh backend/fetch-models.sh --search or supply a Qwen3-Embedding-0.6B GGUF." >&2
    exit 1
fi
exec "${3:-llama-server}" --offline --no-webui --no-slots \
    --host 127.0.0.1 --port "${2:-8081}" --model "$weights" \
    --alias qwen3-embedding-0.6b --embedding --pooling last \
    --parallel 1 --ctx-size 4096 --batch-size 4096 --ubatch-size 4096 \
    --cache-ram 0 --no-cache-prompt
