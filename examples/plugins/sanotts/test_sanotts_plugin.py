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

import struct
import sys
import types
import unittest

import sanotts_plugin as mod


class _FakeResult:
    def __init__(self, audio, sample_rate):
        self.audio = audio
        self.sample_rate = sample_rate


class _FakeSynthesizer:
    created = []

    def __init__(self, voice=None, **kwargs):
        self.voice = voice
        self.kwargs = kwargs
        self.calls = []
        _FakeSynthesizer.created.append(self)

    def synthesize(self, text, duration_length_scale=None):
        self.calls.append((text, duration_length_scale))
        if text == "FAIL":
            raise RuntimeError("synth boom")
        # 4 samples at 12000 Hz so resampling to 24000 Hz produces 8 samples.
        return _FakeResult([0.0, 0.5, 1.0, -1.0], 12000)


class TestSanoTTSPlugin(unittest.TestCase):
    def setUp(self):
        _FakeSynthesizer.created.clear()
        mod._synths.clear()
        mod._rate = 24000
        mod._voices = ["ru-nano", "ru", "en-hfc-nano"]
        mod.plugin.config = {"voice": "ru-nano", "length_scale": 1.0}
        fake_pkg = types.ModuleType("sanotts")
        fake_pkg.Synthesizer = _FakeSynthesizer
        self._orig_sanotts = sys.modules.get("sanotts")
        sys.modules["sanotts"] = fake_pkg

    def tearDown(self):
        if self._orig_sanotts is None:
            sys.modules.pop("sanotts", None)
        else:
            sys.modules["sanotts"] = self._orig_sanotts
        mod._synths.clear()

    def test_resolve_voice(self):
        self.assertEqual(mod.resolve_voice("ru", "ru-RU", {"voice": "ru-nano"}, ["ru-nano", "ru"]), "ru")
        self.assertEqual(mod.resolve_voice("", "en-US", {"voice": "ru-nano"}, ["ru-nano", "en-hfc-nano"]), "ru-nano")
        self.assertEqual(mod.resolve_voice("", "en-US", {}, ["ru-nano", "en-hfc-nano"]), "en-hfc-nano")

    def test_float32_to_pcm16le_resamples_and_clips(self):
        pcm = mod.float32_to_pcm16le([0.0, 1.5, -1.5, 0.0], 12000, 24000)
        self.assertEqual(len(pcm), 8 * 2)
        samples = struct.unpack("<8h", pcm)
        self.assertEqual(samples[0], 0)
        self.assertEqual(max(samples), 32767)
        self.assertEqual(min(samples), -32767)

    def test_synthesize_caches_synthesizer(self):
        pcm1 = mod.synthesize("Привет", "ru-RU", "")
        pcm2 = mod.synthesize("Как дела?", "ru-RU", "ru-nano")
        self.assertEqual(len(pcm1), 16)
        self.assertEqual(len(pcm2), 16)
        self.assertEqual(len(_FakeSynthesizer.created), 1)
        self.assertEqual(len(_FakeSynthesizer.created[0].calls), 2)

    def test_synthesize_empty_and_error(self):
        self.assertEqual(mod.synthesize("   ", "ru-RU", ""), b"")
        with self.assertRaises(RuntimeError):
            mod.synthesize("FAIL", "ru-RU", "ru-nano")


if __name__ == "__main__":
    unittest.main()
