#!/bin/sh
# Copyright 2026 The Marusya-Gemini Authors.
# SPDX-License-Identifier: Apache-2.0
# Launcher for the on-device kws wake word plugin. Resolves model.bin from:
#   1. Explicit config.model (KWS_MODEL),
#   2. Uploaded plugin asset ./model.bin,
#   3. Stock firmware model /usr/share/voice-agent/model.bin.
set -eu
dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

model="${KWS_MODEL:-}"
if [ -n "$model" ]; then
  case "$model" in
    /*) ;;
    *) model="$dir/$model" ;;
  esac
elif [ -f "$dir/model.bin" ]; then
  model="$dir/model.bin"
elif [ -f /usr/share/voice-agent/model.bin ]; then
  model="/usr/share/voice-agent/model.bin"
else
  echo "kws: не найден model.bin (нет /usr/share/voice-agent/model.bin и файл не загружен в настройках плагина)" >&2
  exit 1
fi

if [ ! -f "$model" ]; then
  echo "kws: файл модели не найден: $model" >&2
  exit 1
fi

rate="${KWS_RATE:-16000}"
sp="${KWS_SP_THRESHOLD:-0.2}"
set -- "$dir/kws" detect --rate "$rate" --sp-threshold "$sp" --model "$model"
if [ -n "${KWS_THRESHOLD:-}" ]; then
  set -- "$@" --threshold "$KWS_THRESHOLD"
fi
exec "$@"
