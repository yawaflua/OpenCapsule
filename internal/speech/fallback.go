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
	"fmt"
	"log/slog"

	"github.com/yawaflua/marusya-gemini/internal/models"
)

// FallbackSynthesizer delegates speech synthesis to Primary and falls back to
// Fallback whenever Primary returns an error (unless ctx was cancelled).
// Audio returned by Fallback is resampled to Primary's sample rate if needed
// so the speaker's audio stream format stays unchanged mid-session.
type FallbackSynthesizer struct {
	Primary  Synthesizer
	Fallback Synthesizer
	Logger   *slog.Logger
}

// NewFallback returns a [FallbackSynthesizer]. If primary is nil, fallback is
// returned directly; if fallback is nil, primary is returned directly.
func NewFallback(primary, fallback Synthesizer, log *slog.Logger) Synthesizer {
	if primary == nil {
		return fallback
	}
	if fallback == nil {
		return primary
	}
	if log == nil {
		log = slog.Default()
	}
	return &FallbackSynthesizer{Primary: primary, Fallback: fallback, Logger: log}
}

// Format returns Primary's audio format.
func (f *FallbackSynthesizer) Format() models.AudioFormat {
	return f.Primary.Format()
}

// SetVoice forwards voice selection to Primary when supported.
func (f *FallbackSynthesizer) SetVoice(voice string) {
	if v, ok := f.Primary.(interface{ SetVoice(string) }); ok {
		v.SetVoice(voice)
	}
}

// Voices forwards voice listing to Primary when supported.
func (f *FallbackSynthesizer) Voices() []string {
	if v, ok := f.Primary.(interface{ Voices() []string }); ok {
		return v.Voices()
	}
	return nil
}

// Synthesize speaks text with Primary, falling back to Fallback on error.
func (f *FallbackSynthesizer) Synthesize(ctx context.Context, text, language string) ([]byte, error) {
	pcm, err := f.Primary.Synthesize(ctx, text, language)
	if err == nil {
		return pcm, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	log := f.Logger
	if log == nil {
		log = slog.Default()
	}
	log.Warn("primary TTS failed; using fallback", "err", err)

	fbPCM, fbErr := f.Fallback.Synthesize(ctx, text, language)
	if fbErr != nil {
		return nil, fmt.Errorf("primary TTS failed (%w); fallback TTS failed: %w", err, fbErr)
	}
	dstFmt := f.Primary.Format()
	srcFmt := f.Fallback.Format()
	if srcFmt.SampleRateHertz > 0 && dstFmt.SampleRateHertz > 0 && srcFmt.SampleRateHertz != dstFmt.SampleRateHertz {
		fbPCM = resamplePCM16Mono(fbPCM, srcFmt.SampleRateHertz, dstFmt.SampleRateHertz)
	}
	return fbPCM, nil
}

// resamplePCM16Mono linearly resamples 16-bit little-endian mono PCM from
// srcRate to dstRate.
func resamplePCM16Mono(pcm []byte, srcRate, dstRate int) []byte {
	nSrc := len(pcm) / 2
	if nSrc == 0 || srcRate <= 0 || dstRate <= 0 || srcRate == dstRate {
		return pcm
	}
	nDst := int(int64(nSrc) * int64(dstRate) / int64(srcRate))
	if nDst < 1 {
		nDst = 1
	}
	out := make([]byte, nDst*2)
	for i := 0; i < nDst; i++ {
		pos := float64(i) * float64(srcRate) / float64(dstRate)
		j := int(pos)
		if j >= nSrc-1 {
			copy(out[i*2:i*2+2], pcm[(nSrc-1)*2:nSrc*2])
			continue
		}
		frac := pos - float64(j)
		s0 := int16(binary.LittleEndian.Uint16(pcm[j*2:]))
		s1 := int16(binary.LittleEndian.Uint16(pcm[(j+1)*2:]))
		v := int16(float64(s0) + (float64(s1)-float64(s0))*frac)
		binary.LittleEndian.PutUint16(out[i*2:], uint16(v))
	}
	return out
}
