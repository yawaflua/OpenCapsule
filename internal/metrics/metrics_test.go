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

package metrics

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/models"
)

func TestWritePrometheusCoreAndDeviceStats(t *testing.T) {
	r := New("1.2.3")
	r.SetDevicesConnected(2)
	r.AddActiveSessions(1)
	r.RecordWake("kitchen", "kws")
	r.RecordError("provider", "timeout")
	r.RecordTool("volume_set", "ok", 45*time.Millisecond)
	r.RecordTurn("kitchen", "gemini", "ok", TurnTiming{
		STTMS:   180,
		TTFTMS:  320,
		LLMMS:   600,
		TTSMS:   210,
		TTFAMS:  410,
		TotalMS: 950,
	})
	r.UpdateDeviceStats("kitchen", models.DeviceStats{
		CPUPercent:      25,
		Load1:           0.5,
		MemTotalBytes:   256 << 20,
		MemAvailBytes:   128 << 20,
		AgentRSSBytes:   16 << 20,
		TmpfsTotalBytes: 128 << 20,
		TmpfsUsedBytes:  10 << 20,
		TempC:           48.5,
		HasTemp:         true,
		UptimeSec:       1234,
		WifiRSSIDBm:     -55,
		HasWifi:         true,
	})

	var buf bytes.Buffer
	r.WritePrometheus(&buf)
	out := buf.String()

	for _, want := range []string{
		`marusya_devices_connected 2`,
		`marusya_sessions_active 1`,
		`marusya_wake_detections_total{device="kitchen",source="kws"} 1`,
		`marusya_errors_total{component="provider",kind="timeout"} 1`,
		`marusya_tool_calls_total{status="ok",tool="volume_set"} 1`,
		`marusya_turns_total{device="kitchen",provider="gemini",status="ok"} 1`,
		`marusya_turn_llm_ttft_seconds_count{provider="gemini"} 1`,
		`marusya_turn_ttfa_seconds_count{provider="gemini"} 1`,
		`marusya_speaker_cpu_usage_ratio{device="kitchen"} 0.25`,
		`marusya_speaker_temperature_celsius{device="kitchen"} 48.5`,
		`marusya_speaker_wifi_rssi_dbm{device="kitchen"} -55`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}

	lt, ok := r.LastTurn("kitchen")
	if !ok || lt.TTFTMS != 320 || lt.TTFAMS != 410 {
		t.Fatalf("LastTurn = %+v, %v", lt, ok)
	}
}

func TestPluginMetricsValidationAndCardinality(t *testing.T) {
	r := New("test")
	if err := r.RecordPluginMetric("nikgob", PluginMetric{
		Name:   "stream_speed_bytes_per_sec",
		Kind:   KindGauge,
		Value:  192000,
		Labels: map[string]string{"source": "cache"},
		Help:   "Streaming speed from library.",
	}); err != nil {
		t.Fatalf("valid gauge rejected: %v", err)
	}
	if err := r.RecordPluginMetric("nikgob", PluginMetric{
		Name:   "playback_errors_total",
		Kind:   KindCounter,
		Value:  1,
		Labels: map[string]string{"stage": "ffmpeg"},
	}); err != nil {
		t.Fatalf("valid counter rejected: %v", err)
	}
	if err := r.RecordPluginMetric("nikgob", PluginMetric{
		Name:    "track_start_seconds",
		Kind:    KindHistogram,
		Value:   0.35,
		Buckets: []float64{0.1, 0.5, 1.0},
	}); err != nil {
		t.Fatalf("valid histogram rejected: %v", err)
	}

	// Bad name, negative counter, type mismatch.
	if err := r.RecordPluginMetric("nikgob", PluginMetric{Name: "Bad-Name", Kind: KindCounter, Value: 1}); err == nil {
		t.Fatal("invalid metric name accepted")
	}
	if err := r.RecordPluginMetric("nikgob", PluginMetric{Name: "playback_errors_total", Kind: KindCounter, Value: -1}); err == nil {
		t.Fatal("negative counter accepted")
	}
	if err := r.RecordPluginMetric("nikgob", PluginMetric{Name: "playback_errors_total", Kind: KindGauge, Value: 2}); err == nil {
		t.Fatal("type conflict accepted")
	}

	// Cardinality cap protects server memory.
	for i := range maxPluginSeries {
		if err := r.RecordPluginMetric("noisy", PluginMetric{
			Name:   "events_total",
			Kind:   KindCounter,
			Value:  1,
			Labels: map[string]string{"id": fmt.Sprintf("s%d", i)},
		}); err != nil {
			t.Fatalf("series %d rejected prematurely: %v", i, err)
		}
	}
	if err := r.RecordPluginMetric("noisy", PluginMetric{
		Name:   "events_total",
		Kind:   KindCounter,
		Value:  1,
		Labels: map[string]string{"id": "overflow"},
	}); err == nil {
		t.Fatal("cardinality overflow accepted")
	}

	var buf bytes.Buffer
	r.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		`marusya_plugin_nikgob_stream_speed_bytes_per_sec{source="cache"} 192000`,
		`marusya_plugin_nikgob_playback_errors_total{stage="ffmpeg"} 1`,
		`marusya_plugin_nikgob_track_start_seconds_bucket{le="0.5"} 1`,
		`marusya_plugin_nikgob_track_start_seconds_count 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
