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

package server

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/yawaflua/marusya-gemini/internal/models"
	"github.com/yawaflua/marusya-gemini/pkg/pluginsdk"
)

func TestMetricsEndpointToggleAndAuth(t *testing.T) {
	env := newPanelEnv(t, "")

	// Disabled by default -> 404.
	resp, err := http.Get(env.ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /metrics while disabled = %d, want 404", resp.StatusCode)
	}

	// Enable via settings without token -> 200 Prometheus text.
	cur := env.srv.Settings()
	cur.MetricsEnabled = true
	if _, err := env.srv.UpdateSettings(cur); err != nil {
		t.Fatal(err)
	}
	env.srv.Metrics().UpdateDeviceStats("mini-1", models.DeviceStats{
		CPUPercent:    18.5,
		MemTotalBytes: 256 << 20,
		MemAvailBytes: 120 << 20,
		TempC:         44.0,
		HasTemp:       true,
	})

	resp, err = http.Get(env.ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics while enabled = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), `marusya_speaker_temperature_celsius{device="mini-1"} 44`) {
		t.Fatalf("unexpected /metrics body:\n%s", body)
	}

	// Set Bearer token -> missing/wrong token 401, valid token 200.
	cur.MetricsToken = "prom-secret"
	if _, err := env.srv.UpdateSettings(cur); err != nil {
		t.Fatal(err)
	}
	resp, _ = http.Get(env.ts.URL + "/metrics")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /metrics without token = %d, want 401", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/metrics", nil)
	req.Header.Set("Authorization", "Bearer prom-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics with valid token = %d, want 200", resp.StatusCode)
	}
}

func TestTelemetryPreviewEndpoint(t *testing.T) {
	env := newPanelEnv(t, "")
	env.login()

	cur := env.srv.Settings()
	cur.TelemetryEnabled = true
	if _, err := env.srv.UpdateSettings(cur); err != nil {
		t.Fatal(err)
	}

	code, out := env.do(http.MethodGet, "/panel/api/telemetry/preview", nil, false)
	if code != http.StatusOK {
		t.Fatalf("GET telemetry preview = %d %v", code, out)
	}
	if enabled, _ := out["enabled"].(bool); !enabled {
		t.Fatalf("expected enabled=true, got %v", out)
	}
	rep, _ := out["report"].(map[string]any)
	if id, _ := rep["install_id"].(string); len(id) != 36 {
		t.Fatalf("unexpected install_id in preview: %+v", rep)
	}
}

func TestPluginMetricsExportedOnMetricsEndpoint(t *testing.T) {
	env := newPanelEnv(t, "")
	cur := env.srv.Settings()
	cur.MetricsEnabled = true
	if _, err := env.srv.UpdateSettings(cur); err != nil {
		t.Fatal(err)
	}

	host := &pluginHost{s: env.srv}
	host.ReportMetric("coin", pluginsdk.MetricParams{
		Name:   "flips_total",
		Kind:   "counter",
		Value:  1,
		Labels: map[string]string{"side": "орёл"},
		Help:   "Coin flips by outcome.",
	})
	host.ReportMetric("nikgob", pluginsdk.MetricParams{
		Name:   "stream_speed_bytes_per_sec",
		Kind:   "gauge",
		Value:  524288,
		Labels: map[string]string{"source": "cache"},
	})

	resp, err := http.Get(env.ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	text := string(body)
	if !strings.Contains(text, `marusya_plugin_coin_flips_total{side="орёл"} 1`) {
		t.Fatalf("missing coin metric in /metrics:\n%s", text)
	}
	if !strings.Contains(text, `marusya_plugin_nikgob_stream_speed_bytes_per_sec{source="cache"} 524288`) {
		t.Fatalf("missing nikgob metric in /metrics:\n%s", text)
	}
}
