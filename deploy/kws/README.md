# On-device wake word (`kws`)

By default OpenCapsule can spot the wake word on the server (`marusya-wake`),
which streams idle microphone audio from the speaker continuously. On-device
KWS runs the stock «Маруся» TFLite spotter (`kws`, a static `aarch64-musl`
binary) directly **on the speaker**, so audio only leaves the device after
the wake word (or touch button) fires.

## How it works

- `internal/wakeword/exec` understands both plain one-line-per-hit output and
  JSON spotter output: `{"event":"detection",...}` counts as a detection
  (optional `"keyword"`), while other events (`ready`, `score`) are ignored.
- `kws.cc` runs the stock streaming TFLite model at 16 kHz (`--rate 16000`,
  matching the agent's PCM format) with second-head threshold `0.2`.

## Build

```sh
deploy/kws/build.sh            # -> deploy/kws/build/kws (needs Docker)
make agent                     # agent with JSON spotter and Ready.KWS support
```

## Panel-managed deployment (recommended)

Let the server distribute both the spotter binary and the model into tmpfs on
each speaker (the same way it distributes the agent binary):

1. Put the built spotter next to the agent binary served by `marusya-server`
   (`-agent_dir`): `kws-linux-arm64` alongside `marusya-agent-linux-arm64`.
2. In the web panel (Настройки → Локальное ключевое слово): upload `model.bin`
   and tick «Слушать слово на устройстве». The model is stored at
   `MARUSYA_KWS_MODEL_FILE` (default `/data/kws/model.bin`) and served at
   `/v1/kws/model`; the binary is served at `/v1/kws/{arch}`.
3. Speakers advertising `on_device_kws` pick the offer up from `Ready` on
   (re)connect: they download the binary and model into `MARUSYA_KWS_DIR`
   (default `/tmp/marusya/kws`, tmpfs), verify SHA-256 hashes, and run the
   spotter locally. Uploading a new model or toggling the checkbox reconnects
   KWS-capable speakers once they are idle.
4. While on-device KWS is enabled **and** both binary and model are present,
   the server spotter stays off for KWS-capable speakers — idle audio is not
   streamed. Older agents or an incomplete setup automatically keep using the
   server spotter if configured.

Server defaults: `-kws_enabled` / `MARUSYA_KWS_ENABLED=false`,
`-kws_model_file` / `MARUSYA_KWS_MODEL_FILE=/data/kws/model.bin`.
The panel toggle overrides the env default and is stored in
`MARUSYA_SETTINGS_FILE` only when changed from the default.

## Manual SSH deployment

For manual testing with a static `MARUSYA_WAKE_COMMAND`:

```sh
DEVICE=root@<speaker-ip> CAPSULE_KWS_MODEL=/path/to/model.bin scripts/deploy-kws.sh
```

`model.bin` is the stock firmware model (`/usr/share/voice-agent/model.bin`,
1 224 560 bytes, sha256
`8b33272b9fa8569f85630fd6208f475021ea806a7d79168e070a374569732f3b`). It is not
committed to this repository. Setting `MARUSYA_WAKE_COMMAND` takes precedence
over server-managed KWS so two spotters never run simultaneously.

## Offline check

```sh
deploy/kws/build/kws --wav sample.wav --model model.bin --verbose
```

prints per-chunk scores; «Маруся» speech reaches ~1.0 (threshold `0.994`),
unrelated phrases stay below.
