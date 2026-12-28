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

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yawaflua/marusya-gemini/registry/backend/internal/auth"
	"github.com/yawaflua/marusya-gemini/registry/backend/internal/models"
)

type memTelemetryStore struct {
	mu      sync.Mutex
	reports map[string]models.TelemetryReport
	now     time.Time
}

func (m *memTelemetryStore) UpsertTelemetryReport(_ context.Context, r models.TelemetryReport) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reports == nil {
		m.reports = map[string]models.TelemetryReport{}
	}
	r.UpdatedAt = m.now
	m.reports[r.InstallID] = r
	return nil
}

func (m *memTelemetryStore) ListTelemetryReportsSince(_ context.Context, since time.Time) ([]models.TelemetryReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []models.TelemetryReport
	for _, r := range m.reports {
		if !r.UpdatedAt.Before(since) {
			out = append(out, r)
		}
	}
	return out, nil
}

func TestTelemetryIngestAndPublicStats(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	store := &memTelemetryStore{
		now: now,
		reports: map[string]models.TelemetryReport{
			// Older report (15 days ago): counted in 30d, excluded from 7d.
			uuid.New().String(): {
				InstallID:      uuid.New().String(),
				ServerVersion:  "v1.0.0",
				ServerOS:       "linux",
				ServerArch:     "amd64",
				ProviderKind:   "openai",
				STTKind:        "whisper",
				TTSKind:        "piper",
				KWSMode:        "openwakeword",
				CatalogPlugins: []string{"nikgob"},
				Speakers: []models.TelemetrySpeaker{
					{HardwareModel: "VK Капсула Мини", Board: "mesona113x", SoC: "Amlogic A113X", AgentVersion: "v1.0.0"},
				},
				UpdatedAt: now.Add(-15 * 24 * time.Hour),
			},
		},
	}

	h := NewHandler(gatewayAuthService{}, &auth.Authenticator{}, "", WithTelemetry(store), withClock(func() time.Time { return now }))

	// Invalid install_id -> 400.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/telemetry", strings.NewReader(`{"install_id":"not-a-uuid"}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid uuid status = %d, want 400", rec.Code)
	}

	// Oversized body -> 413.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/telemetry", bytes.NewReader(bytes.Repeat([]byte(" "), maxTelemetryBodyBytes+10)))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", rec.Code)
	}

	// Valid report -> 202.
	id := uuid.New().String()
	payload := models.TelemetryReport{
		InstallID:      id,
		ServerVersion:  "v1.1.0",
		ServerOS:       "linux",
		ServerArch:     "arm64",
		ProviderKind:   "gemini",
		STTKind:        "plugin:tinyasr",
		TTSKind:        "plugin:piper",
		KWSMode:        "sherpa-onnx",
		CatalogPlugins: []string{"nikgob", "nikgob", "tinyasr"},
		Speakers: []models.TelemetrySpeaker{
			{
				HardwareModel:  "VK Капсула Мини",
				Board:          "mesona113x",
				SoC:            "Amlogic A113X",
				AgentVersion:   "v1.1.0",
				CatalogPlugins: []string{"nikgob"},
			},
			{
				HardwareModel: "VK Капсула",
				Board:         "rk3308",
				SoC:           "Rockchip RK3308",
				AgentVersion:  "v1.1.0",
			},
		},
	}
	raw, _ := json.Marshal(payload)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/telemetry", bytes.NewReader(raw))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("valid POST /v1/telemetry = %d %s, want 202", rec.Code, rec.Body.String())
	}

	// Public GET /v1/telemetry/stats (no auth required).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/telemetry/stats", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/telemetry/stats = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var stats models.TelemetryStats
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if stats.Last7d.ActiveServers != 1 || stats.Last7d.TotalSpeakers != 2 {
		t.Fatalf("7d = %+v, want 1 server / 2 speakers", stats.Last7d)
	}
	if stats.Last30d.ActiveServers != 2 || stats.Last30d.TotalSpeakers != 3 {
		t.Fatalf("30d = %+v, want 2 servers / 3 speakers", stats.Last30d)
	}
	// nikgob appeared on both server & speaker of install 1 + install 2 -> counted once per install = 2 in 30d.
	var nikgobCount int
	for _, b := range stats.Last30d.CatalogPlugins {
		if b.Name == "nikgob" {
			nikgobCount = b.Count
		}
	}
	if nikgobCount != 2 {
		t.Fatalf("nikgob 30d count = %d, want 2 (buckets: %+v)", nikgobCount, stats.Last30d.CatalogPlugins)
	}
}
