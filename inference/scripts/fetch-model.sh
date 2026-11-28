#!/usr/bin/env bash
# Downloads SmolLM2-135M-Instruct (~270 MB) into models/smollm2-135m/.
# Uses the Hugging Face CLI (`hf`) when installed (resumable, cached, can pin
# a revision); falls back to plain curl otherwise.
set -euo pipefail
REPO="HuggingFaceTB/SmolLM2-135M-Instruct"
REVISION="${REVISION:-main}"
FILES=(config.json model.safetensors tokenizer.json)
DIR="$(cd "$(dirname "$0")/.." && pwd)/models/smollm2-135m"
mkdir -p "$DIR"

if command -v hf >/dev/null 2>&1; then
  hf download "$REPO" "${FILES[@]}" --revision "$REVISION" --local-dir "$DIR"
else
  for f in "${FILES[@]}"; do
    if [[ -s "$DIR/$f" ]]; then echo "skip $f (exists)"; continue; fi
    echo "fetch $f"
    curl -fL --retry 3 -o "$DIR/$f.part" "https://huggingface.co/$REPO/resolve/$REVISION/$f"
    mv "$DIR/$f.part" "$DIR/$f"
  done
fi
echo "done: $DIR"
