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

// Package telemetry sends periodic, anonymous installation snapshots (speaker
// hardware models, software versions, provider/speech/KWS categories and
// catalog plugin IDs) to the OpenCapsule registry collector. It never includes
// errors, transcripts, IP addresses, device names or API credentials.
package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultInitialDelay = time.Minute
	defaultInterval     = 24 * time.Hour
	sendTimeout         = 5 * time.Second
)

// Report is one anonymous installation snapshot sent to the registry.
type Report struct {
	InstallID      string          `json:"install_id"`
	ServerVersion  string          `json:"server_version"`
	ServerOS       string          `json:"server_os"`
	ServerArch     string          `json:"server_arch"`
	ProviderKind   string          `json:"provider_kind"`
	STTKind        string          `json:"stt_kind,omitempty"`
	TTSKind        string          `json:"tts_kind,omitempty"`
	KWSMode        string          `json:"kws_mode"`
	CatalogPlugins []string        `json:"catalog_plugins,omitempty"`
	Speakers       []SpeakerReport `json:"speakers,omitempty"`
}

// SpeakerReport holds non-identifying hardware and software metadata of one
// connected speaker.
type SpeakerReport struct {
	HardwareModel  string   `json:"hardware_model"`
	Board          string   `json:"board,omitempty"`
	SoC            string   `json:"soc,omitempty"`
	Arch           string   `json:"arch,omitempty"`
	Kernel         string   `json:"kernel,omitempty"`
	AgentVersion   string   `json:"agent_version,omitempty"`
	CatalogPlugins []string `json:"catalog_plugins,omitempty"`
}

// Reporter periodically posts anonymous [Report] snapshots while enabled.
type Reporter struct {
	URL          string
	Client       *http.Client
	Enabled      func() bool
	Build        func() Report
	Logger       *slog.Logger
	InitialDelay time.Duration
	Interval     time.Duration
}

// Run sends an initial report after InitialDelay and repeats every Interval
// until ctx is cancelled.
func (r *Reporter) Run(ctx context.Context) {
	if r.URL == "" || r.Build == nil {
		return
	}
	delay := r.InitialDelay
	if delay == 0 {
		delay = defaultInitialDelay
	}
	interval := r.Interval
	if interval == 0 {
		interval = defaultInterval
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
		r.maybeSend(ctx)
	}

	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			r.maybeSend(ctx)
		}
	}
}

func (r *Reporter) maybeSend(ctx context.Context) {
	if r.Enabled != nil && !r.Enabled() {
		return
	}
	if err := r.SendOnce(ctx); err != nil && ctx.Err() == nil && r.Logger != nil {
		r.Logger.Debug("telemetry send failed", "err", err)
	}
}

// SendOnce builds and posts one telemetry report with a short timeout.
func (r *Reporter) SendOnce(ctx context.Context) error {
	if r.URL == "" || r.Build == nil {
		return nil
	}
	payload, err := json.Marshal(r.Build())
	if err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(sctx, http.MethodPost, r.URL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("telemetry endpoint returned %s", resp.Status)
	}
	return nil
}

// LoadOrCreateID reads a random installation UUID from path, creating and
// persisting one if the file does not exist yet. Empty path returns a fresh
// in-memory UUID.
func LoadOrCreateID(path string) string {
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if id := strings.TrimSpace(string(b)); len(id) == 36 {
				return id
			}
		}
	}
	id := newUUID()
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			tmp, err := os.CreateTemp(filepath.Dir(path), ".telemetry-id-*")
			if err == nil {
				_, werr := tmp.WriteString(id + "\n")
				_ = tmp.Chmod(0o600)
				cerr := tmp.Close()
				if werr == nil && cerr == nil {
					_ = os.Rename(tmp.Name(), path)
				} else {
					_ = os.Remove(tmp.Name())
				}
			}
		}
	}
	return id
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
