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

package models

import (
	"sort"
	"strings"
	"time"
)

// TelemetrySpeaker is the anonymous hardware and version snapshot of one
// connected speaker reported by a marusya-server installation.
type TelemetrySpeaker struct {
	HardwareModel  string   `json:"hardware_model"`
	Board          string   `json:"board,omitempty"`
	SoC            string   `json:"soc,omitempty"`
	Arch           string   `json:"arch,omitempty"`
	Kernel         string   `json:"kernel,omitempty"`
	AgentVersion   string   `json:"agent_version,omitempty"`
	CatalogPlugins []string `json:"catalog_plugins,omitempty"`
}

// TelemetryReport is one anonymous server installation ping stored in Postgres.
type TelemetryReport struct {
	InstallID      string             `json:"install_id"`
	ServerVersion  string             `json:"server_version"`
	ServerOS       string             `json:"server_os"`
	ServerArch     string             `json:"server_arch"`
	ProviderKind   string             `json:"provider_kind"`
	STTKind        string             `json:"stt_kind,omitempty"`
	TTSKind        string             `json:"tts_kind,omitempty"`
	KWSMode        string             `json:"kws_mode"`
	CatalogPlugins []string           `json:"catalog_plugins,omitempty"`
	Speakers       []TelemetrySpeaker `json:"speakers,omitempty"`
	UpdatedAt      time.Time          `json:"updated_at,omitempty"`
}

// TelemetryBucket is one aggregated category count for public statistics.
type TelemetryBucket struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// TelemetryWindowStats holds aggregated anonymous counts for one time window.
type TelemetryWindowStats struct {
	ActiveServers  int               `json:"active_servers"`
	TotalSpeakers  int               `json:"total_speakers"`
	SpeakerModels  []TelemetryBucket `json:"speaker_models"`
	SpeakerBoards  []TelemetryBucket `json:"speaker_boards"`
	SpeakerSoCs    []TelemetryBucket `json:"speaker_socs"`
	Providers      []TelemetryBucket `json:"providers"`
	STTKinds       []TelemetryBucket `json:"stt_kinds"`
	TTSKinds       []TelemetryBucket `json:"tts_kinds"`
	KWSModes       []TelemetryBucket `json:"kws_modes"`
	ServerVersions []TelemetryBucket `json:"server_versions"`
	AgentVersions  []TelemetryBucket `json:"agent_versions"`
	ServerOSArch   []TelemetryBucket `json:"server_os_arch"`
	CatalogPlugins []TelemetryBucket `json:"catalog_plugins"`
}

// TelemetryStats is the public payload served by GET /v1/telemetry/stats.
type TelemetryStats struct {
	GeneratedAt time.Time            `json:"generated_at"`
	Last7d      TelemetryWindowStats `json:"last_7d"`
	Last30d     TelemetryWindowStats `json:"last_30d"`
}

// AggregateTelemetry computes 7-day and 30-day anonymous breakdowns from
// stored telemetry reports.
func AggregateTelemetry(reports []TelemetryReport, now time.Time) TelemetryStats {
	cut7 := now.Add(-7 * 24 * time.Hour)
	cut30 := now.Add(-30 * 24 * time.Hour)
	var r7, r30 []TelemetryReport
	for _, r := range reports {
		if !r.UpdatedAt.Before(cut30) {
			r30 = append(r30, r)
			if !r.UpdatedAt.Before(cut7) {
				r7 = append(r7, r)
			}
		}
	}
	return TelemetryStats{
		GeneratedAt: now.UTC(),
		Last7d:      aggregateWindow(r7),
		Last30d:     aggregateWindow(r30),
	}
}

func aggregateWindow(reports []TelemetryReport) TelemetryWindowStats {
	models := map[string]int{}
	boards := map[string]int{}
	socs := map[string]int{}
	providers := map[string]int{}
	stt := map[string]int{}
	tts := map[string]int{}
	kws := map[string]int{}
	srvVer := map[string]int{}
	agentVer := map[string]int{}
	osArch := map[string]int{}
	plugins := map[string]int{}

	totalSpeakers := 0
	for _, r := range reports {
		incNonEmpty(providers, r.ProviderKind, "unknown")
		if s := strings.TrimSpace(r.STTKind); s != "" {
			stt[s]++
		}
		if s := strings.TrimSpace(r.TTSKind); s != "" {
			tts[s]++
		}
		incNonEmpty(kws, r.KWSMode, "unknown")
		incNonEmpty(srvVer, r.ServerVersion, "unknown")
		if r.ServerOS != "" || r.ServerArch != "" {
			key := strings.TrimSpace(r.ServerOS) + "/" + strings.TrimSpace(r.ServerArch)
			osArch[strings.Trim(key, "/")]++
		}

		// Count each catalog plugin at most once per installation.
		seenPlugins := map[string]struct{}{}
		for _, id := range r.CatalogPlugins {
			if id = strings.TrimSpace(id); id != "" {
				seenPlugins[id] = struct{}{}
			}
		}

		for _, sp := range r.Speakers {
			totalSpeakers++
			incNonEmpty(models, sp.HardwareModel, "unknown")
			if b := strings.TrimSpace(sp.Board); b != "" {
				boards[b]++
			}
			if s := strings.TrimSpace(sp.SoC); s != "" {
				socs[s]++
			}
			incNonEmpty(agentVer, sp.AgentVersion, "unknown")
			for _, id := range sp.CatalogPlugins {
				if id = strings.TrimSpace(id); id != "" {
					seenPlugins[id] = struct{}{}
				}
			}
		}
		for id := range seenPlugins {
			plugins[id]++
		}
	}

	return TelemetryWindowStats{
		ActiveServers:  len(reports),
		TotalSpeakers:  totalSpeakers,
		SpeakerModels:  sortedBuckets(models, 20),
		SpeakerBoards:  sortedBuckets(boards, 20),
		SpeakerSoCs:    sortedBuckets(socs, 20),
		Providers:      sortedBuckets(providers, 20),
		STTKinds:       sortedBuckets(stt, 20),
		TTSKinds:       sortedBuckets(tts, 20),
		KWSModes:       sortedBuckets(kws, 10),
		ServerVersions: sortedBuckets(srvVer, 20),
		AgentVersions:  sortedBuckets(agentVer, 20),
		ServerOSArch:   sortedBuckets(osArch, 15),
		CatalogPlugins: sortedBuckets(plugins, 30),
	}
}

func incNonEmpty(m map[string]int, v, fallback string) {
	v = strings.TrimSpace(v)
	if v == "" {
		v = fallback
	}
	m[v]++
}

func sortedBuckets(m map[string]int, limit int) []TelemetryBucket {
	out := make([]TelemetryBucket, 0, len(m))
	for k, v := range m {
		out = append(out, TelemetryBucket{Name: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
