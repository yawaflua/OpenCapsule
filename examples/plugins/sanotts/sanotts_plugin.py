# Copyright 2026 The Marusya-Gemini Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Offline speech synthesis plugin powered by sanoTTS (https://github.com/Ampixa/sanoTTS).

Runs locally on CPU with pure NumPy (no PyTorch, no ONNX Runtime) using tiny
neural voices (~200 KB for ru-nano at 24 kHz, ~3.1 MB for ru at 22 kHz).
Can be selected as a provider's primary TTS ("plugin:sanotts/sanotts") or as a
server/provider backup TTS (MARUSYA_FALLBACK_TTS=plugin:sanotts/sanotts).
"""

import array
import os
import sys
import threading
import time

try:
    from marusya_plugin import Plugin
except ImportError:  # running directly from the repository
    sys.path.insert(
        0,
        os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "..", "sdk", "python"),
    )
    from marusya_plugin import Plugin

DEFAULT_SAMPLE_RATE = 24000
DEFAULT_VOICES = ["ru-nano", "ru", "en-hfc-nano", "heart-nano", "uk-nano", "de-nano"]
LANG_FALLBACK_VOICES = {
    "ru": "ru-nano",
    "uk": "uk-nano",
    "en": "en-hfc-nano",
    "de": "de-nano",
    "fr": "fr-nano",
    "es": "es-nano",
    "it": "it-nano",
    "pl": "pl-nano",
    "tr": "tr-nano",
    "kk": "kk-nano",
}
DURATION_BUCKETS = [0.02, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0]

plugin = Plugin()

_lock = threading.Lock()
_synths = {}  # voice_name -> sanotts.Synthesizer
_rate = DEFAULT_SAMPLE_RATE
_voices = list(DEFAULT_VOICES)


def _metric_observe(name, value, labels, help_text, buckets):
    fn = getattr(plugin, "metric_observe", None)
    if callable(fn):
        fn(name, value, labels, help_text, buckets)


def _metric_inc(name, delta, labels, help_text):
    fn = getattr(plugin, "metric_inc", None)
    if callable(fn):
        fn(name, delta, labels, help_text)


@plugin.on_init
def on_init(host):
    global _rate, _voices
    cfg = plugin.config or {}
    _rate = int(cfg.get("sample_rate") or DEFAULT_SAMPLE_RATE)
    raw_voices = cfg.get("voices")
    if isinstance(raw_voices, list) and raw_voices:
        _voices = [str(v).strip() for v in raw_voices if str(v).strip()]
    else:
        _voices = list(DEFAULT_VOICES)
    default_voice = str(cfg.get("voice") or "").strip()
    if default_voice and default_voice not in _voices:
        _voices.insert(0, default_voice)
    with _lock:
        _synths.clear()
    plugin.set_speech("sanotts", sample_rate=_rate, voices=_voices)


def resolve_voice(voice, language, cfg, available):
    """Choose the sanoTTS voice name for one synthesis request."""
    v = (voice or "").strip()
    if v:
        return v
    default_voice = str((cfg or {}).get("voice") or "").strip()
    if default_voice:
        return default_voice
    lang = (language or "").strip().lower().split("-")[0].split("_")[0]
    candidate = LANG_FALLBACK_VOICES.get(lang)
    if candidate and (not available or candidate in available):
        return candidate
    if available:
        return available[0]
    return candidate or "ru-nano"


def _resolve_cache_dir(cfg):
    raw = str((cfg or {}).get("cache_dir") or "").strip()
    if raw:
        return os.path.expanduser(raw)
    data_dir = os.environ.get("MARUSYA_PLUGIN_DATA_DIR", "").strip()
    if data_dir:
        return os.path.join(data_dir, "voices")
    return None


def _get_synthesizer(voice_name, cfg):
    with _lock:
        cached = _synths.get(voice_name)
        if cached is not None:
            return cached

    try:
        import sanotts  # type: ignore[import-not-found]
    except ImportError as exc:
        raise RuntimeError(
            'sanoTTS не установлен: выполните pip install "sanotts[piper]"'
        ) from exc

    kwargs = {}
    voice_dir = str((cfg or {}).get("voice_dir") or "").strip()
    if voice_dir:
        kwargs["voice_dir"] = os.path.expanduser(voice_dir)
    cache_dir = _resolve_cache_dir(cfg)
    if cache_dir:
        os.makedirs(cache_dir, exist_ok=True)
        kwargs["cache_dir"] = cache_dir
    piperlite_g2p = str((cfg or {}).get("piperlite_g2p") or "espeak").strip()
    if piperlite_g2p:
        kwargs["piperlite_g2p"] = piperlite_g2p

    synth = sanotts.Synthesizer(voice=voice_name, **kwargs)
    with _lock:
        _synths[voice_name] = synth
    return synth


def float32_to_pcm16le(samples, src_rate, dst_rate):
    """Convert float32 mono samples in [-1, 1] to 16-bit LE mono PCM,
    linearly resampling when src_rate != dst_rate."""
    try:
        import numpy as np  # type: ignore[import-not-found]
    except ImportError:
        np = None

    if np is not None:
        arr = np.asarray(samples, dtype=np.float32).reshape(-1)
        if arr.size == 0:
            return b""
        if src_rate > 0 and dst_rate > 0 and src_rate != dst_rate:
            n_dst = max(1, int(round(arr.size * dst_rate / src_rate)))
            x_old = np.linspace(0.0, 1.0, arr.size, endpoint=False)
            x_new = np.linspace(0.0, 1.0, n_dst, endpoint=False)
            arr = np.interp(x_new, x_old, arr).astype(np.float32)
        clipped = np.clip(arr, -1.0, 1.0)
        return np.round(clipped * 32767.0).astype("<i2").tobytes()

    # Pure-stdlib fallback (primarily for unit tests without numpy).
    seq = list(samples)
    if not seq:
        return b""
    if src_rate > 0 and dst_rate > 0 and src_rate != dst_rate:
        n_src = len(seq)
        n_dst = max(1, int(round(n_src * dst_rate / src_rate)))
        resampled = []
        for i in range(n_dst):
            pos = i * src_rate / dst_rate
            j = int(pos)
            if j >= n_src - 1:
                resampled.append(float(seq[-1]))
            else:
                frac = pos - j
                resampled.append(float(seq[j]) + (float(seq[j + 1]) - float(seq[j])) * frac)
        seq = resampled

    out = array.array("h")
    for s in seq:
        v = max(-1.0, min(1.0, float(s)))
        out.append(int(round(v * 32767.0)))
    if sys.byteorder == "big":
        out.byteswap()
    return out.tobytes()


@plugin.synthesizer("sanotts", "sanoTTS (офлайн, сверхлёгкий)")
def synthesize(text, language, voice):
    text = (text or "").strip()
    if not text:
        return b""
    cfg = plugin.config or {}
    voice_name = resolve_voice(voice, language, cfg, _voices)
    start = time.monotonic()
    try:
        synth = _get_synthesizer(voice_name, cfg)
        length_scale = cfg.get("length_scale")
        if length_scale is not None:
            res = synth.synthesize(text, duration_length_scale=float(length_scale))
        else:
            res = synth.synthesize(text)
        pcm = float32_to_pcm16le(res.audio, int(res.sample_rate), _rate)
    except Exception:
        _metric_inc(
            "synthesize_errors_total",
            1,
            {"voice": voice_name},
            "Failed sanoTTS synthesis calls by voice.",
        )
        raise
    _metric_observe(
        "synthesize_duration_seconds",
        time.monotonic() - start,
        {"voice": voice_name},
        "Duration of sanoTTS synthesis calls in seconds.",
        DURATION_BUCKETS,
    )
    _metric_inc(
        "synthesize_chars_total",
        len(text),
        {"voice": voice_name},
        "Total characters synthesized by sanoTTS.",
    )
    return pcm


if __name__ == "__main__":
    plugin.run()
