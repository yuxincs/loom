#!/bin/sh
# Serve Loom's default embedding model locally, with one request per slot.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
models=${LOOM_MODELS:-"$here/../models"}
weights=${1:-"$models/embedding-eval/qwen3-0.6b.gguf"}
if [ ! -r "$weights" ]; then
    echo "Install the default weights with sh backend/fetch-models.sh --search or supply a Qwen3-Embedding-0.6B GGUF." >&2
    exit 1
fi
exec "${LLAMA_SERVER:-llama-server}" --offline --no-webui --no-slots \
    --host 127.0.0.1 --port "${PORT:-8081}" --model "$weights" \
    --alias qwen3-embedding-0.6b --embedding --pooling last \
    --parallel 1 --ctx-size 4096 --batch-size 4096 --ubatch-size 4096 \
    --cache-ram 0 --no-cache-prompt
