#!/bin/sh
# Copyright 2026 The Marusya-Gemini Authors.
# SPDX-License-Identifier: Apache-2.0
# Build kws for aarch64-musl and place it in ./build/kws (next to this script).
# Reuses the capsule-kws docker cache: only the final compile reruns when
# kws.cc changes.
set -eu
cd "$(dirname "$0")"
docker build -t capsule-kws .
id=$(docker create capsule-kws /kws)
trap 'docker rm -f "$id" >/dev/null 2>&1 || true' EXIT
mkdir -p build
docker cp "$id:/kws" build/kws
chmod +x build/kws
echo "built $(file -b build/kws 2>/dev/null || echo build/kws)"
