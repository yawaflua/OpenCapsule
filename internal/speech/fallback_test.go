// Copyright 2026 The Marusya-Gemini Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package speech

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/yawaflua/marusya-gemini/internal/models"
)

type stubSynth struct {
	format models.AudioFormat
	pcm    []byte
	err    error
	calls  int
	voice  string
	voices []string
}

func (s *stubSynth) Format() models.AudioFormat { return s.format }
func (s *stubSynth) SetVoice(v string)          { s.voice = v }
func (s *stubSynth) Voices() []string           { return s.voices }
func (s *stubSynth) Synthesize(_ context.Context, _, _ string) ([]byte, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return s.pcm, nil
}

func TestFallbackSynthesizerPrimarySuccess(t *testing.T) {
	pri := &stubSynth{format: models.DefaultOutputFormat, pcm: []byte{1, 2, 3, 4}, voices: []string{"Kore"}}
	fb := &stubSynth{format: models.DefaultOutputFormat, pcm: []byte{9, 9}}
	syn := NewFallback(pri, fb, nil)

	if syn.Format() != models.DefaultOutputFormat {
		t.Fatalf("Format = %+v, want PCM24k", syn.Format())
	}
	syn.(interface{ SetVoice(string) }).SetVoice("Aoede")
	if pri.voice != "Aoede" {
		t.Fatalf("SetVoice not forwarded: got %q", pri.voice)
	}
	if vs := syn.(interface{ Voices() []string }).Voices(); len(vs) != 1 || vs[0] != "Kore" {
		t.Fatalf("Voices = %v", vs)
	}

	got, err := syn.Synthesize(context.Background(), "привет", "ru-RU")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || fb.calls != 0 {
		t.Fatalf("got %v, fb.calls=%d", got, fb.calls)
	}
}

func TestFallbackSynthesizerFallsBackAndResamples(t *testing.T) {
	pri := &stubSynth{format: models.DefaultOutputFormat, err: errors.New("upstream 503")}
	// 16000 Hz -> 24000 Hz should expand 100 samples (200 bytes) to 150 samples (300 bytes).
	srcPCM := make([]byte, 200)
	for i := 0; i < 100; i++ {
		binary.LittleEndian.PutUint16(srcPCM[i*2:], uint16(int16(i*100)))
	}
	fb := &stubSynth{format: models.DeviceInputFormat, pcm: srcPCM}
	syn := NewFallback(pri, fb, nil)

	got, err := syn.Synthesize(context.Background(), "привет", "ru-RU")
	if err != nil {
		t.Fatal(err)
	}
	if pri.calls != 1 || fb.calls != 1 {
		t.Fatalf("calls pri=%d fb=%d, want 1,1", pri.calls, fb.calls)
	}
	if len(got) != 300 {
		t.Fatalf("resampled bytes = %d, want 300", len(got))
	}
}

func TestFallbackSynthesizerRespectsContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pri := &stubSynth{format: models.DefaultOutputFormat, err: context.Canceled}
	fb := &stubSynth{format: models.DefaultOutputFormat, pcm: []byte{1, 2}}
	syn := NewFallback(pri, fb, nil)

	if _, err := syn.Synthesize(ctx, "привет", "ru-RU"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if fb.calls != 0 {
		t.Fatalf("fallback must not run on cancelled ctx, calls=%d", fb.calls)
	}
}

func TestFallbackSynthesizerBothFail(t *testing.T) {
	pri := &stubSynth{format: models.DefaultOutputFormat, err: errors.New("primary boom")}
	fb := &stubSynth{format: models.DefaultOutputFormat, err: errors.New("fallback boom")}
	syn := NewFallback(pri, fb, nil)

	_, err := syn.Synthesize(context.Background(), "привет", "ru-RU")
	if err == nil || !strings.Contains(err.Error(), "primary boom") || !strings.Contains(err.Error(), "fallback boom") {
		t.Fatalf("err = %v", err)
	}
}
