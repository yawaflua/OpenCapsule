#!/bin/sh
# Copyright 2026 The Marusya-Gemini Authors.
# SPDX-License-Identifier: Apache-2.0
# Install the on-device kws wakeword spotter on a speaker and point the
# marusya-agent at it via MARUSYA_WAKE_COMMAND.
#
#   DEVICE=root@192.168.14.14 scripts/deploy-kws.sh
#
# Prereqs: deploy/kws/build.sh has produced deploy/kws/build/kws, and the
# *fork* agent is already being served by marusya-server (older agents
# treat the spotter's {"event":"ready"} heartbeat as a detection).
# Serving the fork agent from the server: put the built
# bin/marusya-agent-linux-arm64 into a directory on the server host and
# point MARUSYA_AGENT_DIR at it (docker-compose override example:
#   services: { marusya-server: { environment: { MARUSYA_AGENT_DIR: /agentdir },
#     volumes: [ ./agent-bin:/agentdir:ro ] } })
#
# Model lookup: $CAPSULE_KWS_MODEL, deploy/kws/model.bin,
# ~/Code/mini/capsule/kws/model.bin.
set -eu

DEVICE=${DEVICE:-root@192.168.14.14}
cd "$(dirname "$0")/.."
KWS_BIN=${KWS_BIN:-deploy/kws/build/kws}

KWS_MODEL=${CAPSULE_KWS_MODEL:-}
if [ -z "$KWS_MODEL" ]; then
	for c in deploy/kws/model.bin "$HOME/Code/mini/capsule/kws/model.bin"; do
		[ -f "$c" ] && KWS_MODEL=$c && break
	done
fi

[ -x "$KWS_BIN" ] || { echo "error: $KWS_BIN missing - run deploy/kws/build.sh first" >&2; exit 1; }
[ -n "$KWS_MODEL" ] && [ -f "$KWS_MODEL" ] || {
	echo "error: model.bin not found (set CAPSULE_KWS_MODEL=/path/to/model.bin)" >&2; exit 1; }

echo "deploying kws: bin=$KWS_BIN model=$KWS_MODEL -> $DEVICE"
ssh "$DEVICE" 'mkdir -p /etc/capsule/wakeword'
scp "$KWS_BIN" "$DEVICE:/usr/local/bin/kws.new"
scp "$KWS_MODEL" "$DEVICE:/etc/capsule/wakeword/model.bin"
ssh "$DEVICE" '
	set -e
	chmod 0755 /usr/local/bin/kws.new && mv /usr/local/bin/kws.new /usr/local/bin/kws
	conf=/etc/conf.d/marusya-agent
	cmd='MARUSYA_WAKE_COMMAND="/usr/local/bin/kws detect --rate 16000 --sp-threshold 0.2"'
	if grep -q "^MARUSYA_WAKE_COMMAND=" "$conf"; then
		sed -i "s#^MARUSYA_WAKE_COMMAND=.*#$cmd#" "$conf"
	else
		echo "$cmd" >> "$conf"
	fi
	grep "^MARUSYA_WAKE_COMMAND=" "$conf"
	rc-service marusya-agent restart
'
echo "done - say the wake word to test (server wake can be disabled afterwards)"
