#!/bin/sh
# Downloads TinyASR runtime model pack and Silero VAD from Hugging Face into ./models/.
# Usage: ./download-models.sh [pack]   (default pack: en-ru-uk)
set -eu

PACK="${1:-en-ru-uk}"
BASE_URL="https://huggingface.co/TelegramMessenger/TinyASR/resolve/main/models"
DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)/models"

mkdir -p "$DIR"

download() {
    name="$1"
    dest="$DIR/$name"
    if [ -s "$dest" ]; then
        echo "already exists: $dest"
        return
    fi
    echo "downloading $name ..."
    curl -fL --progress-bar "$BASE_URL/$name" -o "$dest.tmp"
    mv "$dest.tmp" "$dest"
}

download "${PACK}.tzf.gz"
download "silero_vad.onnx.gz"
echo "done: $DIR"
