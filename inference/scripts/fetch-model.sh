#!/usr/bin/env bash
# Downloads SmolLM2-135M-Instruct (~270 MB) into models/smollm2-135m/.
set -euo pipefail
REPO="HuggingFaceTB/SmolLM2-135M-Instruct"
DIR="$(cd "$(dirname "$0")/.." && pwd)/models/smollm2-135m"
mkdir -p "$DIR"
for f in config.json model.safetensors tokenizer.json; do
  if [[ -s "$DIR/$f" ]]; then echo "skip $f (exists)"; continue; fi
  echo "fetch $f"
  curl -fL --retry 3 -o "$DIR/$f.part" "https://huggingface.co/$REPO/resolve/main/$f"
  mv "$DIR/$f.part" "$DIR/$f"
done
echo "done: $DIR"
