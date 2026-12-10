# On-device wake word (kws) — fork addition

Stock OpenCapsule spots the wake word on the server (`marusya-wake`): the
speaker streams its microphone continuously, which costs bandwidth and
sends room audio off-device all the time. This fork adds the opposite:
the original stock «Маруся» TFLite spotter running **on the speaker**
(`kws`, a static aarch64-musl binary), driven by the agent's existing
`-wake_command` exec detector. Audio only leaves the speaker after the
wake word (or the touch button) fires.

## What changed vs upstream

- `internal/wakeword/exec` now also understands JSON spotter output:
  `{"event":"detection",...}` counts as a detection (with optional
  `"keyword"`), other events (`ready`, `score`) are ignored. Plain
  one-line-per-hit output keeps working unchanged.
- `kws.cc` (copied from the capsule project): `--rate 16000` is honored
  (the agent feeds 16 kHz PCM; the original is 48 kHz with an internal
  decimator), and the second-head threshold defaults to the stock 0.2.

## Build + deploy

```sh
deploy/kws/build.sh            # -> deploy/kws/build/kws (needs Docker)
make agent                     # fork agent with the JSON-aware detector
```

Serve the fork agent from `marusya-server` (`-agent_dir`, file
`marusya-agent-linux-arm64` — see `scripts/deploy-kws.sh` header for the
docker-compose override), then:

```sh
DEVICE=root@<speaker-ip> scripts/deploy-kws.sh
```

This installs `kws` to `/usr/local/bin/kws` and `model.bin` to
`/etc/capsule/wakeword/model.bin` on the speaker, sets
`MARUSYA_WAKE_COMMAND="/usr/local/bin/kws detect --rate 16000 --sp-threshold 0.2"`
in `/etc/conf.d/marusya-agent` and restarts the agent. Deploy the fork
agent **before** enabling the wake command: older agents treat every
stdout line as a detection, including the `ready` heartbeat.

`model.bin` is the stock firmware model
(`/usr/share/voice-agent/model.bin`, 1 224 560 bytes, sha256
`8b33272b9fa8569f85630fd6208f475021ea806a7d79168e070a374569732f3b`).
It is not committed here; `deploy-kws.sh` looks for it at
`$CAPSULE_KWS_MODEL`, `./deploy/kws/model.bin`, then
`~/Code/mini/capsule/kws/model.bin`.

## Panel-managed deployment

Instead of SSH-ing the files over, let the server hand them out (the
same way it hands out the agent binary):

1. Put the built spotter next to the agent binary the server serves
   (`-agent_dir`): `kws-linux-arm64` alongside
   `marusya-agent-linux-arm64`.
2. In the web panel (Настройки): upload your `model.bin` and tick
   «Слушать слово на устройстве». The model is stored on the server
   (`MARUSYA_KWS_MODEL_FILE`, default `/data/kws/model.bin`) and served
   at `/v1/kws/model`; the binary at `/v1/kws/{arch}`.
3. Speakers pick the offer up from `Ready` on (re)connect: they
   download binary+model into `MARUSYA_KWS_DIR`
   (default `/etc/capsule/wakeword`), verify the model's SHA-256 from
   the offer, and run the spotter locally. Toggling the checkbox
   reconnects the speakers so the change applies immediately.
4. While the toggle is on, the server spotter stays off for every
   speaker (`serverWake` is gated on it) — idle audio is not streamed.

Server side defaults: `-kws_enabled` / `MARUSYA_KWS_ENABLED=false`,
`-kws_model_file` / `MARUSYA_KWS_MODEL_FILE=/data/kws/model.bin`.
The panel toggle overrides the env default and is stored in the
settings file like the other settings.

## Turning the server spotter off

With the on-device spotter active the server one is redundant- and
bandwidth-wasteful: clear the wake words on the server (panel →
Настройки → wake words empty, or drop `MARUSYA_WAKE_WORDS` from the
server env and restart). The agent then stops streaming idle audio;
the touch button keeps working as before.

## Offline check

```sh
deploy/kws/build/kws --wav sample.wav --model model.bin --verbose
```

prints per-chunk scores; «Маруся» speech reaches ~1.0 (threshold 0.994),
unrelated phrases stay below.
