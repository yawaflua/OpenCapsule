#!/bin/sh
# Copyright 2026 The Marusya-Gemini Authors.
# SPDX-License-Identifier: Apache-2.0
# Install the on-device kws wakeword spotter on a speaker and point
# marusya-agent at it via MARUSYA_WAKE_COMMAND.
#
#   DEVICE=root@192.168.1.10 scripts/deploy-kws.sh
#
# Prefer the panel-managed deployment (putting kws-linux-arm64 into -agent_dir
# and uploading model.bin in the web panel) so files are re-downloaded into
# tmpfs automatically on every reboot. Use this script only for manual testing
# or speakers with persistent writable storage (set KWS_DIR accordingly).
#
# Prereqs: examples/plugins/kws/build.sh has produced examples/plugins/kws/build/kws,
# and the current marusya-agent is deployed on the speaker.
#
# Model lookup: $CAPSULE_KWS_MODEL, examples/plugins/kws/model.bin.
set -eu

if [ -z "${DEVICE:-}" ]; then
	echo "usage: DEVICE=root@<speaker-ip> [KWS_DIR=/tmp/marusya/kws] scripts/deploy-kws.sh" >&2
	exit 1
fi

cd "$(dirname "$0")/.."
KWS_BIN=${KWS_BIN:-examples/plugins/kws/build/kws}
KWS_DIR=${KWS_DIR:-/tmp/marusya/kws}

KWS_MODEL=${CAPSULE_KWS_MODEL:-}
if [ -z "$KWS_MODEL" ] && [ -f examples/plugins/kws/model.bin ]; then
	KWS_MODEL=examples/plugins/kws/model.bin
fi

[ -x "$KWS_BIN" ] || { echo "error: $KWS_BIN missing - run examples/plugins/kws/build.sh first" >&2; exit 1; }
[ -n "$KWS_MODEL" ] && [ -f "$KWS_MODEL" ] || {
	echo "error: model.bin not found (set CAPSULE_KWS_MODEL=/path/to/model.bin)" >&2; exit 1; }

case "$KWS_DIR" in
	""|*[\'\"\\[:space:]]*)
		echo "error: invalid KWS_DIR: $KWS_DIR" >&2
		exit 1
		;;
esac

echo "deploying kws: bin=$KWS_BIN model=$KWS_MODEL -> $DEVICE ($KWS_DIR)"
ssh "$DEVICE" "mkdir -p '$KWS_DIR' && cat > '$KWS_DIR/kws.new' && chmod 0755 '$KWS_DIR/kws.new' && mv -f '$KWS_DIR/kws.new' '$KWS_DIR/kws'" < "$KWS_BIN"
ssh "$DEVICE" "cat > '$KWS_DIR/model.bin.new' && chmod 0644 '$KWS_DIR/model.bin.new' && mv -f '$KWS_DIR/model.bin.new' '$KWS_DIR/model.bin'" < "$KWS_MODEL"
ssh "$DEVICE" "sh -s '$KWS_DIR'" <<'EOF'
set -eu
kws_dir=$1
conf=/etc/conf.d/marusya-agent
cmd="MARUSYA_WAKE_COMMAND=\"${kws_dir}/kws detect --rate 16000 --sp-threshold 0.2 --model ${kws_dir}/model.bin\""
if grep -q '^MARUSYA_WAKE_COMMAND=' "$conf"; then
	sed -i "s#^MARUSYA_WAKE_COMMAND=.*#${cmd}#" "$conf"
else
	printf '%s\n' "$cmd" >> "$conf"
fi
grep '^MARUSYA_WAKE_COMMAND=' "$conf"
rc-service marusya-agent restart
EOF
echo "done - say the wake word to test (server wake can be disabled afterwards)"
