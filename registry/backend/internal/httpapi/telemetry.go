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
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yawaflua/marusya-gemini/registry/backend/internal/adapters"
	"github.com/yawaflua/marusya-gemini/registry/backend/internal/models"
)

const (
	maxTelemetryBodyBytes = 16 << 10
	maxTelemetryPlugins   = 64
	maxTelemetrySpeakers  = 32
	maxFieldLen           = 64
)

// Option configures optional dependencies of [NewHandler].
type Option func(*handlerOptions)

type handlerOptions struct {
	telemetry adapters.TelemetryStore
	now       func() time.Time
}

// WithTelemetry enables POST /v1/telemetry and GET /v1/telemetry/stats backed
// by store.
func WithTelemetry(store adapters.TelemetryStore) Option {
	return func(o *handlerOptions) {
		o.telemetry = store
	}
}

func withClock(now func() time.Time) Option {
	return func(o *handlerOptions) {
		o.now = now
	}
}

func registerTelemetryRoutes(mux *http.ServeMux, store adapters.TelemetryStore, nowFn func() time.Time) {
	if store == nil {
		return
	}
	if nowFn == nil {
		nowFn = time.Now
	}

	mux.HandleFunc("POST /v1/telemetry", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxTelemetryBodyBytes+1))
		if err != nil {
			writeTelemetryError(w, http.StatusBadRequest, "не удалось прочитать тело запроса")
			return
		}
		if len(body) > maxTelemetryBodyBytes {
			writeTelemetryError(w, http.StatusRequestEntityTooLarge, "слишком большой пакет телеметрии")
			return
		}
		var rep models.TelemetryReport
		if err := json.Unmarshal(body, &rep); err != nil {
			writeTelemetryError(w, http.StatusBadRequest, "некорректный JSON")
			return
		}
		sanitized, ok := sanitizeTelemetryReport(rep)
		if !ok {
			writeTelemetryError(w, http.StatusBadRequest, "некорректный install_id (ожидается UUID)")
			return
		}
		if err := store.UpsertTelemetryReport(r.Context(), sanitized); err != nil {
			writeTelemetryError(w, http.StatusInternalServerError, "не удалось сохранить отчёт телеметрии")
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	mux.HandleFunc("GET /v1/telemetry/stats", func(w http.ResponseWriter, r *http.Request) {
		now := nowFn().UTC()
		reports, err := store.ListTelemetryReportsSince(r.Context(), now.Add(-30*24*time.Hour))
		if err != nil {
			writeTelemetryError(w, http.StatusInternalServerError, "не удалось загрузить статистику")
			return
		}
		stats := models.AggregateTelemetry(reports, now)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=60")
		_ = json.NewEncoder(w).Encode(stats)
	})
}

func sanitizeTelemetryReport(in models.TelemetryReport) (models.TelemetryReport, bool) {
	id, err := uuid.Parse(strings.TrimSpace(in.InstallID))
	if err != nil {
		return models.TelemetryReport{}, false
	}
	out := models.TelemetryReport{
		InstallID:      id.String(),
		ServerVersion:  cleanStr(in.ServerVersion, maxFieldLen),
		ServerOS:       cleanStr(in.ServerOS, 32),
		ServerArch:     cleanStr(in.ServerArch, 32),
		ProviderKind:   cleanStr(in.ProviderKind, maxFieldLen),
		STTKind:        cleanStr(in.STTKind, maxFieldLen),
		TTSKind:        cleanStr(in.TTSKind, maxFieldLen),
		KWSMode:        cleanStr(in.KWSMode, 32),
		CatalogPlugins: cleanStrings(in.CatalogPlugins, maxTelemetryPlugins, maxFieldLen),
	}
	if len(in.Speakers) > 0 {
		limit := min(len(in.Speakers), maxTelemetrySpeakers)
		out.Speakers = make([]models.TelemetrySpeaker, 0, limit)
		for _, sp := range in.Speakers[:limit] {
			out.Speakers = append(out.Speakers, models.TelemetrySpeaker{
				HardwareModel:  cleanStr(sp.HardwareModel, maxFieldLen),
				Board:          cleanStr(sp.Board, maxFieldLen),
				SoC:            cleanStr(sp.SoC, maxFieldLen),
				Arch:           cleanStr(sp.Arch, 32),
				Kernel:         cleanStr(sp.Kernel, maxFieldLen),
				AgentVersion:   cleanStr(sp.AgentVersion, maxFieldLen),
				CatalogPlugins: cleanStrings(sp.CatalogPlugins, maxTelemetryPlugins, maxFieldLen),
			})
		}
	}
	return out, true
}

func cleanStr(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) > maxLen {
		s = s[:maxLen]
	}
	return s
}

func cleanStrings(in []string, maxCount, maxLen int) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, min(len(in), maxCount))
	out := make([]string, 0, min(len(in), maxCount))
	for _, s := range in {
		if len(out) >= maxCount {
			break
		}
		s = cleanStr(s, maxLen)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func writeTelemetryError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}
