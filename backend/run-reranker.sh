#!/bin/sh
# Launch the local 50-candidate BGE configuration in the foreground.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
if [ "$#" -gt 3 ]; then
    echo "usage: sh backend/run-reranker.sh [GGUF [PORT [LLAMA_SERVER]]]" >&2
    exit 2
fi
weights=${1:-"$here/../models/rerank-eval/bge.gguf"}
if [ ! -r "$weights" ]; then
    echo "Install the default weights with sh backend/fetch-models.sh --search or supply a BGE reranker GGUF." >&2
    exit 1
fi
exec "${3:-llama-server}" --offline --no-webui --no-slots \
    --host 127.0.0.1 --port "${2:-8082}" --model "$weights" \
    --alias bge-reranker-v2-m3 --reranking \
    --parallel 25 --ctx-size 25600 --batch-size 8192 --ubatch-size 8192 \
    --cache-ram 0 --no-cache-prompt
