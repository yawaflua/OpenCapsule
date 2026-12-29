#!/usr/bin/env bash
# Copyright 2026 The Marusya-Gemini Authors.
# SPDX-License-Identifier: Apache-2.0
#
# Build, package, and optionally publish all example plugins from
# examples/plugins/ to a Marusya plugin registry (default: https://marusya.ywfl.dev).
#
# Compiled server plugins default to --arch universal (bundling both linux/amd64
# and linux/arm64 binaries behind a tiny POSIX /bin/sh exec wrapper so one ZIP
# works on x86_64 servers and arm64 boards like Raspberry Pi out of the box).
# Agent binaries for the speaker are always static linux/arm64.
#
# Usage:
#   scripts/publish-plugins.sh [--arch universal|amd64|arm64] [--only id1,id2] [--build-only|--upload-only]
#   REGISTRY_TOKEN=<jwt> scripts/publish-plugins.sh [--registry https://marusya.ywfl.dev]

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REGISTRY_URL="${MARUSYA_PLUGIN_REGISTRY:-https://marusya.ywfl.dev}"
SERVER_ARCH="universal"
OUT_DIR="${ROOT_DIR}/dist/plugins"
BUILD_ONLY=0
UPLOAD_ONLY=0
ONLY_LIST=""
GIT_URL="https://github.com/yawaflua/OpenCapsule"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --arch) SERVER_ARCH="$2"; shift 2 ;;
    --registry) REGISTRY_URL="$2"; shift 2 ;;
    --out) OUT_DIR="$2"; shift 2 ;;
    --only) ONLY_LIST="$2"; shift 2 ;;
    --build-only) BUILD_ONLY=1; shift ;;
    --upload-only) UPLOAD_ONLY=1; shift ;;
    -h|--help)
      sed -n '4,15p' "$0"
      exit 0
      ;;
    *) echo "unknown flag: $1" >&2; exit 2 ;;
  esac
done

case "$SERVER_ARCH" in
  universal|amd64|arm64) ;;
  *) echo "--arch must be universal, amd64, or arm64" >&2; exit 2 ;;
esac

if [[ "$BUILD_ONLY" -eq 1 && "$UPLOAD_ONLY" -eq 1 ]]; then
  echo "cannot combine --build-only and --upload-only" >&2
  exit 2
fi

if [[ "$BUILD_ONLY" -eq 0 && -z "${REGISTRY_TOKEN:-}" ]]; then
  echo "REGISTRY_TOKEN is not set (use --build-only to only build ZIP archives)" >&2
  exit 1
fi

mkdir -p "$OUT_DIR"
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

write_arch_launcher() {
  local dst="$1"
  local base="$2"
  cat >"$dst" <<EOF
#!/bin/sh
set -eu
dir=\$(CDPATH= cd -- "\$(dirname -- "\$0")" && pwd)
case "\$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported server architecture: \$(uname -m)" >&2; exit 1 ;;
esac
exec "\$dir/${base}-\$arch" "\$@"
EOF
  chmod 0755 "$dst"
}

build_go_server() {
  local pkg="$1"
  local stage_dir="$2"
  local bin_name="$3"
  case "$SERVER_ARCH" in
    universal)
      CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' \
        -o "${stage_dir}/${bin_name}-amd64" "$pkg"
      CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '-s -w' \
        -o "${stage_dir}/${bin_name}-arm64" "$pkg"
      write_arch_launcher "${stage_dir}/${bin_name}" "$bin_name"
      ;;
    amd64|arm64)
      CGO_ENABLED=0 GOOS=linux GOARCH="$SERVER_ARCH" go build -trimpath -ldflags '-s -w' \
        -o "${stage_dir}/${bin_name}" "$pkg"
      ;;
  esac
}

build_rust_tinyasr_target() {
  local arch="$1"
  local out_bin="$2"
  local manifest="${ROOT_DIR}/examples/plugins/tinyasr/Cargo.toml"
  case "$arch" in
    amd64)
      if rustup target list --installed 2>/dev/null | grep -qx 'x86_64-unknown-linux-musl'; then
        cargo build --release --manifest-path "$manifest" --target x86_64-unknown-linux-musl
        cp "${ROOT_DIR}/examples/plugins/tinyasr/target/x86_64-unknown-linux-musl/release/tinyasr" "$out_bin"
      else
        cargo build --release --manifest-path "$manifest"
        cp "${ROOT_DIR}/examples/plugins/tinyasr/target/release/tinyasr" "$out_bin"
      fi
      ;;
    arm64)
      if command -v aarch64-linux-gnu-gcc >/dev/null 2>&1 && rustup target list --installed 2>/dev/null | grep -qx 'aarch64-unknown-linux-gnu'; then
        CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER=aarch64-linux-gnu-gcc \
          cargo build --release --manifest-path "$manifest" --target aarch64-unknown-linux-gnu
        cp "${ROOT_DIR}/examples/plugins/tinyasr/target/aarch64-unknown-linux-gnu/release/tinyasr" "$out_bin"
      else
        echo "arm64 Rust cross-compiler missing (install gcc-aarch64-linux-gnu and rustup target add aarch64-unknown-linux-gnu)" >&2
        return 1
      fi
      ;;
  esac
  chmod 0755 "$out_bin"
}

package_plugin() {
  local id="$1"
  local src="${ROOT_DIR}/examples/plugins/${id}"
  local stage="${WORK_DIR}/${id}"
  local zip_path="${OUT_DIR}/${id}.zip"
  rm -rf "$stage" "$zip_path"
  mkdir -p "$stage"

  cp "${src}/plugin.json" "${stage}/plugin.json"
  if [[ -f "${src}/README.md" ]]; then
    cp "${src}/README.md" "${stage}/README.md"
  fi

  case "$id" in
    coin|mood|ollama|piper|sanotts|ytmusic)
      for py in "${src}"/*.py; do
        local bn
        bn="$(basename "$py")"
        [[ "$bn" == test_* ]] && continue
        cp "$py" "${stage}/${bn}"
      done
      cp "${ROOT_DIR}/sdk/python/marusya_plugin.py" "${stage}/marusya_plugin.py"
      ;;
    dice)
      build_go_server "./examples/plugins/dice" "$stage" "dice"
      ;;
    airplay)
      build_go_server "./examples/plugins/airplay" "$stage" "airplay-server"
      CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '-s -w' \
        -o "${stage}/airplay-agent" ./examples/plugins/airplay
      ;;
    nikgob)
      build_go_server "./examples/plugins/nikgob" "$stage" "nikgob-server"
      CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '-s -w' \
        -o "${stage}/nikgob-agent" ./examples/plugins/nikgob
      ;;
    speaker-stats)
      cp "${src}/server.py" "${stage}/server.py"
      cp "${ROOT_DIR}/sdk/python/marusya_plugin.py" "${stage}/marusya_plugin.py"
      aarch64-linux-gnu-g++ -std=c++17 -O2 -pthread -static \
        -I "${ROOT_DIR}/sdk/cpp" "${src}/agent.cpp" -o "${stage}/speaker-stats"
      chmod 0755 "${stage}/speaker-stats"
      ;;
    tinyasr)
      cp "${src}/download-models.sh" "${stage}/download-models.sh"
      chmod 0755 "${stage}/download-models.sh"
      case "$SERVER_ARCH" in
        universal)
          build_rust_tinyasr_target amd64 "${stage}/tinyasr-amd64"
          build_rust_tinyasr_target arm64 "${stage}/tinyasr-arm64"
          write_arch_launcher "${stage}/tinyasr" "tinyasr"
          ;;
        amd64|arm64)
          build_rust_tinyasr_target "$SERVER_ARCH" "${stage}/tinyasr"
          ;;
      esac
      ;;
    kws)
      if [[ ! -x "${src}/build/kws" ]]; then
        "${src}/build.sh"
      fi
      cp "${src}/build/kws" "${stage}/kws"
      chmod 0755 "${stage}/kws"
      cp "${src}/run.sh" "${stage}/run.sh"
      chmod 0755 "${stage}/run.sh"
      ;;
    *)
      echo "unknown plugin: $id" >&2
      return 1
      ;;
  esac

  (cd "$stage" && zip -q -r "$zip_path" .)
  echo "built ${zip_path} ($(du -h "$zip_path" | cut -f1))"
}

publish_plugin() {
  local id="$1"
  local zip_path="${OUT_DIR}/${id}.zip"
  local manifest="${ROOT_DIR}/examples/plugins/${id}/plugin.json"
  local readme_file="${ROOT_DIR}/examples/plugins/${id}/README.md"

  python3 - "$id" "$zip_path" "$manifest" "$readme_file" "$REGISTRY_URL" "$GIT_URL" "$SERVER_ARCH" <<'PY'
import base64
import json
import os
import sys
import urllib.error
import urllib.request

plugin_id, zip_path, manifest_path, readme_path, base_url, git_url, arch = sys.argv[1:]
token = os.environ["REGISTRY_TOKEN"]
base_url = base_url.rstrip("/")

with open(manifest_path, "r", encoding="utf-8") as f:
    man = json.load(f)

version = man["version"]
name = man.get("name") or plugin_id
desc = man.get("description") or name
readme = ""
if os.path.isfile(readme_path):
    with open(readme_path, "r", encoding="utf-8") as f:
        readme = f.read()

with open(zip_path, "rb") as f:
    archive_b64 = base64.b64encode(f.read()).decode("ascii")

def api(method, path, payload=None):
    data = None if payload is None else json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(
        base_url + path,
        data=data,
        method=method,
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
            "Accept": "application/json",
            "User-Agent": "marusya-publish/1.0",
        },
    )
    try:
        with urllib.request.urlopen(req, timeout=120) as resp:
            raw = resp.read().decode("utf-8")
            return resp.status, (json.loads(raw) if raw else {})
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        try:
            body = json.loads(raw)
        except Exception:
            body = {"raw": raw}
        return e.code, body

# 1. Look up or create project by slug.
created = False
code, proj = api("GET", f"/v1/projects/slug/{plugin_id}")
if code == 404:
    code, proj = api("POST", "/v1/projects", {
        "slug": plugin_id,
        "name": name,
        "description": desc,
        "git_url": git_url,
    })
    if code not in (200, 201):
        raise SystemExit(f"{plugin_id}: create project failed ({code}): {proj}")
    created = True
    print(f"  created project {plugin_id} ({proj['id']})")
elif code != 200:
    raise SystemExit(f"{plugin_id}: lookup failed ({code}): {proj}")

proj_id = proj["id"]
status = proj.get("status", "")

# 2. Skip if this exact version already exists; inherit licenses/authors if any.
existing_licenses = None
existing_authors = None
code, vers = api("GET", f"/v1/projects/{proj_id}/versions?pageSize=100")
if code == 200:
    for v in vers.get("versions") or []:
        if v.get("version") == version:
            print(f"  version {plugin_id}@{version} already exists; skipping upload")
            sys.exit(0)
        meta = v.get("metadata") or {}
        if existing_licenses is None and meta.get("licenses"):
            existing_licenses = meta["licenses"]
        if existing_authors is None and meta.get("authors"):
            existing_authors = meta["authors"]

# 3. Upload version.
arch_note = "linux/amd64 + linux/arm64" if arch == "universal" else f"linux/{arch}"
changelog = f"Release {version} (server: {arch_note})."
metadata = {
    "slug": plugin_id,
    "description": desc,
    "licenses": existing_licenses or ["Apache-2.0"],
    "authors": existing_authors or ["yawaflua"],
    "abi_version": "1",
    "api_version": "1",
}
payload = {
    "version": version,
    "description": desc,
    "changelog": changelog,
    "readme": readme,
    "tag": "VERSION_TAG_RELEASE",
    "metadata": metadata,
    "archive": {
        "content_type": "application/zip",
        "data": archive_b64,
    },
}
code, ver = api("POST", f"/v1/projects/{proj_id}/versions", payload)
if code not in (200, 201):
    raise SystemExit(f"{plugin_id}: upload version {version} failed ({code}): {ver}")
print(f"  uploaded {plugin_id}@{version} ({ver.get('id')})")

# 4. If project is not yet published, submit and approve as admin.
if status != "PROJECT_STATUS_PUBLISHED":
    code, req_obj = api("POST", f"/v1/projects/{proj_id}:submit", {"comment": f"Initial release {version}"})
    if code not in (200, 201):
        raise SystemExit(f"{plugin_id}: submit failed ({code}): {req_obj}")
    req_id = req_obj["id"]
    code, rev = api("POST", f"/v1/admin/project-review-requests/{req_id}:review", {
        "decision": "REVIEW_DECISION_APPROVE",
        "comment": "Official OpenCapsule plugin release",
    })
    if code not in (200, 201):
        raise SystemExit(f"{plugin_id}: admin approve failed ({code}): {rev}")
    print(f"  approved and published {plugin_id}@{version}")
PY
}

ALL_PLUGINS=(coin dice mood ollama piper ytmusic airplay nikgob speaker-stats tinyasr sanotts)
if [[ -n "$ONLY_LIST" ]]; then
  IFS=',' read -r -a PLUGINS <<<"$ONLY_LIST"
else
  PLUGINS=("${ALL_PLUGINS[@]}")
fi

cd "$ROOT_DIR"
for id in "${PLUGINS[@]}"; do
  echo "==> ${id} (${SERVER_ARCH})"
  if [[ "$UPLOAD_ONLY" -eq 0 ]]; then
    package_plugin "$id"
  elif [[ ! -f "${OUT_DIR}/${id}.zip" ]]; then
    echo "missing archive ${OUT_DIR}/${id}.zip (build it first or drop --upload-only)" >&2
    exit 1
  fi
  if [[ "$BUILD_ONLY" -eq 0 ]]; then
    publish_plugin "$id"
  fi
done

echo "Done!"
