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

// Package metrics collects server timings, error counters, speaker hardware
// stats and plugin-reported custom metrics, and renders them in Prometheus
// text exposition format (0.0.4) using only the standard library.
package metrics

import (
	"fmt"
	"io"
	"math"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/models"
)

// Kind identifies a metric type for plugin-reported metrics.
type Kind string

const (
	KindCounter   Kind = "counter"
	KindGauge     Kind = "gauge"
	KindHistogram Kind = "histogram"
)

// PluginMetric is one metric update sent by a plugin over JSON-RPC.
type PluginMetric struct {
	Name    string            `json:"name"`
	Kind    Kind              `json:"kind"`
	Value   float64           `json:"value"`
	Labels  map[string]string `json:"labels,omitempty"`
	Help    string            `json:"help,omitempty"`
	Buckets []float64         `json:"buckets,omitempty"`
}

// TurnTiming summarizes the latencies of one completed turn for a speaker.
type TurnTiming struct {
	Provider string    `json:"provider,omitempty"`
	STTMS    int64     `json:"stt_ms,omitempty"`
	TTFTMS   int64     `json:"ttft_ms,omitempty"`
	LLMMS    int64     `json:"llm_ms,omitempty"`
	TTSMS    int64     `json:"tts_ms,omitempty"`
	TTFAMS   int64     `json:"ttfa_ms,omitempty"`
	TotalMS  int64     `json:"total_ms,omitempty"`
	At       time.Time `json:"at"`
}

var (
	defaultLatencyBuckets = []float64{0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8, 16, 30}
	metricNameRE          = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	labelNameRE           = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

const (
	maxPluginLabels = 6
	maxPluginSeries = 128
	maxLabelValLen  = 96
)

type family struct {
	name    string
	help    string
	kind    Kind
	buckets []float64 // only for histograms
	// key is canonical sorted "k=v,..." label string.
	counters map[string]*counterSeries
	gauges   map[string]*gaugeSeries
	hists    map[string]*histSeries
}

type counterSeries struct {
	labels map[string]string
	val    float64
}

type gaugeSeries struct {
	labels map[string]string
	val    float64
}

type histSeries struct {
	labels  map[string]string
	buckets []float64
	counts  []uint64 // len == len(buckets)
	sum     float64
	count   uint64
}

// Registry holds all server, speaker and plugin metrics. It is safe for
// concurrent use.
type Registry struct {
	mu       sync.RWMutex
	version  string
	families map[string]*family

	devices  map[string]models.DeviceStats
	lastTurn map[string]TurnTiming

	// pluginSeries tracks unique series per plugin to bound memory use.
	pluginSeries map[string]map[string]struct{}

	devicesConnected int
	sessionsActive   int
}

// New creates a metrics registry tagged with the server build version.
func New(version string) *Registry {
	r := &Registry{
		version:      version,
		families:     map[string]*family{},
		devices:      map[string]models.DeviceStats{},
		lastTurn:     map[string]TurnTiming{},
		pluginSeries: map[string]map[string]struct{}{},
	}
	r.ensureFamily("marusya_turns_total", "Total assistant turns by device, provider and status.", KindCounter, nil)
	r.ensureFamily("marusya_wake_detections_total", "Wake word activations by device and source.", KindCounter, nil)
	r.ensureFamily("marusya_errors_total", "Server and pipeline errors by component and kind.", KindCounter, nil)
	r.ensureFamily("marusya_tool_calls_total", "Tool calls executed by tool name and status.", KindCounter, nil)
	r.ensureFamily("marusya_tool_duration_seconds", "Tool execution duration in seconds.", KindHistogram, defaultLatencyBuckets)
	r.ensureFamily("marusya_turn_stt_duration_seconds", "Speech recognition duration per turn in seconds.", KindHistogram, defaultLatencyBuckets)
	r.ensureFamily("marusya_turn_llm_ttft_seconds", "Time to first token from the model in seconds.", KindHistogram, defaultLatencyBuckets)
	r.ensureFamily("marusya_turn_llm_duration_seconds", "Total model turn duration in seconds.", KindHistogram, defaultLatencyBuckets)
	r.ensureFamily("marusya_turn_tts_duration_seconds", "Speech synthesis duration per turn in seconds.", KindHistogram, defaultLatencyBuckets)
	r.ensureFamily("marusya_turn_ttfa_seconds", "Time to first audio chunk sent to the speaker in seconds.", KindHistogram, defaultLatencyBuckets)
	r.ensureFamily("marusya_turn_total_duration_seconds", "Total turn duration from turn end to completion in seconds.", KindHistogram, defaultLatencyBuckets)
	return r
}

func (r *Registry) ensureFamily(name, help string, kind Kind, buckets []float64) *family {
	if f, ok := r.families[name]; ok {
		return f
	}
	f := &family{
		name:    name,
		help:    help,
		kind:    kind,
		buckets: slices.Clone(buckets),
	}
	switch kind {
	case KindCounter:
		f.counters = map[string]*counterSeries{}
	case KindGauge:
		f.gauges = map[string]*gaugeSeries{}
	case KindHistogram:
		if len(f.buckets) == 0 {
			f.buckets = slices.Clone(defaultLatencyBuckets)
		}
		f.hists = map[string]*histSeries{}
	}
	r.families[name] = f
	return f
}

func (r *Registry) inc(name string, delta float64, labels map[string]string) {
	if math.IsNaN(delta) || math.IsInf(delta, 0) || delta < 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.families[name]
	if f == nil || f.kind != KindCounter {
		return
	}
	k := labelKey(labels)
	s, ok := f.counters[k]
	if !ok {
		s = &counterSeries{labels: cloneLabels(labels)}
		f.counters[k] = s
	}
	s.val += delta
}

func (r *Registry) observe(name string, val float64, labels map[string]string) {
	if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.families[name]
	if f == nil || f.kind != KindHistogram {
		return
	}
	observeHist(f, val, labels)
}

func observeHist(f *family, val float64, labels map[string]string) {
	k := labelKey(labels)
	s, ok := f.hists[k]
	if !ok {
		s = &histSeries{
			labels:  cloneLabels(labels),
			buckets: f.buckets,
			counts:  make([]uint64, len(f.buckets)),
		}
		f.hists[k] = s
	}
	for i, ub := range s.buckets {
		if val <= ub {
			s.counts[i]++
		}
	}
	s.sum += val
	s.count++
}

// SetDevicesConnected updates the gauge of currently connected speakers.
func (r *Registry) SetDevicesConnected(n int) {
	r.mu.Lock()
	r.devicesConnected = n
	r.mu.Unlock()
}

// AddActiveSessions adjusts the gauge of open model sessions.
func (r *Registry) AddActiveSessions(delta int) {
	r.mu.Lock()
	r.sessionsActive += delta
	if r.sessionsActive < 0 {
		r.sessionsActive = 0
	}
	r.mu.Unlock()
}

// RecordTurn records a completed/cancelled/failed turn and its stage timings.
func (r *Registry) RecordTurn(device, providerName, status string, t TurnTiming) {
	if status == "" {
		status = "ok"
	}
	r.inc("marusya_turns_total", 1, map[string]string{"device": device, "provider": providerName, "status": status})
	pl := map[string]string{"provider": providerName}
	if t.STTMS > 0 {
		r.observe("marusya_turn_stt_duration_seconds", float64(t.STTMS)/1000.0, pl)
	}
	if t.TTFTMS > 0 {
		r.observe("marusya_turn_llm_ttft_seconds", float64(t.TTFTMS)/1000.0, pl)
	}
	if t.LLMMS > 0 {
		r.observe("marusya_turn_llm_duration_seconds", float64(t.LLMMS)/1000.0, pl)
	}
	if t.TTSMS > 0 {
		r.observe("marusya_turn_tts_duration_seconds", float64(t.TTSMS)/1000.0, pl)
	}
	if t.TTFAMS > 0 {
		r.observe("marusya_turn_ttfa_seconds", float64(t.TTFAMS)/1000.0, pl)
	}
	if t.TotalMS > 0 {
		r.observe("marusya_turn_total_duration_seconds", float64(t.TotalMS)/1000.0, pl)
	}
	if device != "" && (t.TotalMS > 0 || t.TTFAMS > 0 || t.STTMS > 0) {
		if t.At.IsZero() {
			t.At = time.Now()
		}
		if t.Provider == "" {
			t.Provider = providerName
		}
		r.mu.Lock()
		r.lastTurn[device] = t
		r.mu.Unlock()
	}
}

// LastTurn returns the most recent turn timing snapshot for device, if any.
func (r *Registry) LastTurn(device string) (TurnTiming, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.lastTurn[device]
	return t, ok
}

// RecordWake records one wake word detection.
func (r *Registry) RecordWake(device, source string) {
	r.inc("marusya_wake_detections_total", 1, map[string]string{"device": device, "source": source})
}

// RecordError records a server or pipeline error categorized by component and kind.
func (r *Registry) RecordError(component, kind string) {
	if component == "" {
		component = "server"
	}
	if kind == "" {
		kind = "error"
	}
	r.inc("marusya_errors_total", 1, map[string]string{"component": component, "kind": kind})
}

// RecordTool records one tool execution and its latency.
func (r *Registry) RecordTool(tool, status string, d time.Duration) {
	r.inc("marusya_tool_calls_total", 1, map[string]string{"tool": tool, "status": status})
	if d >= 0 {
		r.observe("marusya_tool_duration_seconds", d.Seconds(), map[string]string{"tool": tool})
	}
}

// UpdateDeviceStats stores the latest resource snapshot for a speaker.
func (r *Registry) UpdateDeviceStats(device string, st models.DeviceStats) {
	r.mu.Lock()
	r.devices[device] = st
	r.mu.Unlock()
}

// DeviceStats returns the latest resource snapshot for device, if any.
func (r *Registry) DeviceStats(device string) (models.DeviceStats, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	st, ok := r.devices[device]
	return st, ok
}

// RemoveDevice clears live resource gauges for a disconnected speaker.
func (r *Registry) RemoveDevice(device string) {
	r.mu.Lock()
	delete(r.devices, device)
	r.mu.Unlock()
}

// RecordPluginMetric validates and records one custom metric update reported
// by pluginID. Names are prefixed as marusya_plugin_<plugin>_<name> and series
// cardinality per plugin is bounded to protect server memory.
func (r *Registry) RecordPluginMetric(pluginID string, m PluginMetric) error {
	if math.IsNaN(m.Value) || math.IsInf(m.Value, 0) {
		return fmt.Errorf("metric value must be finite")
	}
	if !metricNameRE.MatchString(m.Name) {
		return fmt.Errorf("invalid metric name %q", m.Name)
	}
	if m.Kind != KindCounter && m.Kind != KindGauge && m.Kind != KindHistogram {
		return fmt.Errorf("invalid metric kind %q", m.Kind)
	}
	if m.Kind == KindCounter && m.Value < 0 {
		return fmt.Errorf("counter increment must be non-negative")
	}
	if len(m.Labels) > maxPluginLabels {
		return fmt.Errorf("too many labels (max %d)", maxPluginLabels)
	}
	cleanLabels := make(map[string]string, len(m.Labels))
	for k, v := range m.Labels {
		if !labelNameRE.MatchString(k) || k == "le" {
			return fmt.Errorf("invalid label name %q", k)
		}
		if len(v) > maxLabelValLen {
			v = v[:maxLabelValLen]
		}
		cleanLabels[k] = v
	}

	prefix := sanitizeID(pluginID)
	if prefix == "" {
		return fmt.Errorf("invalid plugin id %q", pluginID)
	}
	fullName := "marusya_plugin_" + prefix + "_" + m.Name

	var buckets []float64
	if m.Kind == KindHistogram {
		buckets = sanitizeBuckets(m.Buckets)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if existing, ok := r.families[fullName]; ok && existing.kind != m.Kind {
		return fmt.Errorf("metric %q already registered as %s", fullName, existing.kind)
	}

	seriesID := fullName + "|" + labelKey(cleanLabels)
	seen := r.pluginSeries[pluginID]
	if seen == nil {
		seen = map[string]struct{}{}
		r.pluginSeries[pluginID] = seen
	}
	if _, ok := seen[seriesID]; !ok {
		if len(seen) >= maxPluginSeries {
			return fmt.Errorf("plugin %q exceeded max metric series (%d)", pluginID, maxPluginSeries)
		}
		seen[seriesID] = struct{}{}
	}

	help := strings.ReplaceAll(strings.TrimSpace(m.Help), "\n", " ")
	f := r.ensureFamily(fullName, help, m.Kind, buckets)
	if f.help == "" && help != "" {
		f.help = help
	}

	k := labelKey(cleanLabels)
	switch m.Kind {
	case KindCounter:
		s, ok := f.counters[k]
		if !ok {
			s = &counterSeries{labels: cleanLabels}
			f.counters[k] = s
		}
		s.val += m.Value
	case KindGauge:
		s, ok := f.gauges[k]
		if !ok {
			s = &gaugeSeries{labels: cleanLabels}
			f.gauges[k] = s
		}
		s.val = m.Value
	case KindHistogram:
		observeHist(f, m.Value, cleanLabels)
	}
	return nil
}

// WritePrometheus writes all metrics in Prometheus text exposition format 0.0.4.
func (r *Registry) WritePrometheus(w io.Writer) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Build & process gauges.
	writeHeader(w, "marusya_build_info", "OpenCapsule server build metadata.", KindGauge)
	fmt.Fprintf(w, "marusya_build_info{go_version=%q,version=%q} 1\n", runtime.Version(), r.version)

	writeHeader(w, "marusya_devices_connected", "Number of speakers currently connected.", KindGauge)
	fmt.Fprintf(w, "marusya_devices_connected %d\n", r.devicesConnected)

	writeHeader(w, "marusya_sessions_active", "Number of active model sessions.", KindGauge)
	fmt.Fprintf(w, "marusya_sessions_active %d\n", r.sessionsActive)

	// Speaker hardware gauges.
	r.writeDeviceMetricsLocked(w)

	// Server & plugin metric families in deterministic alphabetical order.
	names := make([]string, 0, len(r.families))
	for name := range r.families {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		f := r.families[name]
		switch f.kind {
		case KindCounter:
			if len(f.counters) == 0 {
				continue
			}
			writeHeader(w, f.name, f.help, f.kind)
			for _, k := range sortedKeys(f.counters) {
				s := f.counters[k]
				fmt.Fprintf(w, "%s%s %s\n", f.name, formatLabels(s.labels), formatFloat(s.val))
			}
		case KindGauge:
			if len(f.gauges) == 0 {
				continue
			}
			writeHeader(w, f.name, f.help, f.kind)
			for _, k := range sortedKeys(f.gauges) {
				s := f.gauges[k]
				fmt.Fprintf(w, "%s%s %s\n", f.name, formatLabels(s.labels), formatFloat(s.val))
			}
		case KindHistogram:
			if len(f.hists) == 0 {
				continue
			}
			writeHeader(w, f.name, f.help, f.kind)
			for _, k := range sortedKeys(f.hists) {
				s := f.hists[k]
				for i, ub := range s.buckets {
					bl := cloneLabelsAlloc(s.labels, 1)
					bl["le"] = formatFloat(ub)
					fmt.Fprintf(w, "%s_bucket%s %d\n", f.name, formatLabels(bl), s.counts[i])
				}
				bl := cloneLabelsAlloc(s.labels, 1)
				bl["le"] = "+Inf"
				fmt.Fprintf(w, "%s_bucket%s %d\n", f.name, formatLabels(bl), s.count)
				fmt.Fprintf(w, "%s_sum%s %s\n", f.name, formatLabels(s.labels), formatFloat(s.sum))
				fmt.Fprintf(w, "%s_count%s %d\n", f.name, formatLabels(s.labels), s.count)
			}
		}
	}
}

func (r *Registry) writeDeviceMetricsLocked(w io.Writer) {
	if len(r.devices) == 0 {
		return
	}
	devs := sortedKeys(r.devices)

	writeHeader(w, "marusya_speaker_cpu_usage_ratio", "Speaker CPU utilization ratio (0..1).", KindGauge)
	for _, id := range devs {
		fmt.Fprintf(w, "marusya_speaker_cpu_usage_ratio{device=%s} %s\n", quoteLabel(id), formatFloat(r.devices[id].CPUPercent/100.0))
	}
	writeHeader(w, "marusya_speaker_load1", "Speaker 1-minute load average.", KindGauge)
	for _, id := range devs {
		fmt.Fprintf(w, "marusya_speaker_load1{device=%s} %s\n", quoteLabel(id), formatFloat(r.devices[id].Load1))
	}
	writeHeader(w, "marusya_speaker_memory_total_bytes", "Speaker total RAM in bytes.", KindGauge)
	for _, id := range devs {
		fmt.Fprintf(w, "marusya_speaker_memory_total_bytes{device=%s} %d\n", quoteLabel(id), r.devices[id].MemTotalBytes)
	}
	writeHeader(w, "marusya_speaker_memory_available_bytes", "Speaker available RAM in bytes.", KindGauge)
	for _, id := range devs {
		fmt.Fprintf(w, "marusya_speaker_memory_available_bytes{device=%s} %d\n", quoteLabel(id), r.devices[id].MemAvailBytes)
	}
	writeHeader(w, "marusya_speaker_agent_rss_bytes", "marusya-agent resident memory size in bytes.", KindGauge)
	for _, id := range devs {
		fmt.Fprintf(w, "marusya_speaker_agent_rss_bytes{device=%s} %d\n", quoteLabel(id), r.devices[id].AgentRSSBytes)
	}
	writeHeader(w, "marusya_speaker_tmpfs_total_bytes", "Speaker /tmp tmpfs capacity in bytes.", KindGauge)
	for _, id := range devs {
		fmt.Fprintf(w, "marusya_speaker_tmpfs_total_bytes{device=%s} %d\n", quoteLabel(id), r.devices[id].TmpfsTotalBytes)
	}
	writeHeader(w, "marusya_speaker_tmpfs_used_bytes", "Speaker /tmp tmpfs used bytes.", KindGauge)
	for _, id := range devs {
		fmt.Fprintf(w, "marusya_speaker_tmpfs_used_bytes{device=%s} %d\n", quoteLabel(id), r.devices[id].TmpfsUsedBytes)
	}
	writeHeader(w, "marusya_speaker_uptime_seconds", "Speaker OS uptime in seconds.", KindGauge)
	for _, id := range devs {
		fmt.Fprintf(w, "marusya_speaker_uptime_seconds{device=%s} %s\n", quoteLabel(id), formatFloat(r.devices[id].UptimeSec))
	}

	var hasTemp, hasWifi bool
	for _, id := range devs {
		if r.devices[id].HasTemp {
			hasTemp = true
		}
		if r.devices[id].HasWifi {
			hasWifi = true
		}
	}
	if hasTemp {
		writeHeader(w, "marusya_speaker_temperature_celsius", "Speaker SoC temperature in Celsius.", KindGauge)
		for _, id := range devs {
			if st := r.devices[id]; st.HasTemp {
				fmt.Fprintf(w, "marusya_speaker_temperature_celsius{device=%s} %s\n", quoteLabel(id), formatFloat(st.TempC))
			}
		}
	}
	if hasWifi {
		writeHeader(w, "marusya_speaker_wifi_rssi_dbm", "Speaker Wi-Fi signal level in dBm.", KindGauge)
		for _, id := range devs {
			if st := r.devices[id]; st.HasWifi {
				fmt.Fprintf(w, "marusya_speaker_wifi_rssi_dbm{device=%s} %d\n", quoteLabel(id), st.WifiRSSIDBm)
			}
		}
	}
}

func writeHeader(w io.Writer, name, help string, kind Kind) {
	if help != "" {
		fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	}
	fmt.Fprintf(w, "# TYPE %s %s\n", name, kind)
}

func sanitizeID(id string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(id) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

func sanitizeBuckets(in []float64) []float64 {
	var out []float64
	for _, v := range in {
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return slices.Clone(defaultLatencyBuckets)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > 20 {
		out = out[:20]
	}
	return out
}

func cloneLabels(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	return cloneLabelsAlloc(in, 0)
}

func cloneLabelsAlloc(in map[string]string, extra int) map[string]string {
	out := make(map[string]string, len(in)+extra)
	for k, v := range in {
		out[k] = v
	}
	return out
}

func labelKey(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := sortedKeys(labels)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\x00')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(labels[k])
	}
	return b.String()
}

func formatLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := sortedKeys(labels)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(quoteLabel(labels[k]))
	}
	b.WriteByte('}')
	return b.String()
}

func quoteLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return `"` + v + `"`
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
