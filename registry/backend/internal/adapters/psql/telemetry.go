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

package psql

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/yawaflua/marusya-gemini/registry/backend/internal/adapters"
	"github.com/yawaflua/marusya-gemini/registry/backend/internal/models"
)

var _ adapters.TelemetryStore = (*psql)(nil)

// UpsertTelemetryReport stores or updates the latest anonymous report for an
// installation ID.
func (p *psql) UpsertTelemetryReport(ctx context.Context, r models.TelemetryReport) error {
	plugins := r.CatalogPlugins
	if plugins == nil {
		plugins = []string{}
	}
	pluginsJSON, err := json.Marshal(plugins)
	if err != nil {
		return fmt.Errorf("marshal catalog plugins: %w", err)
	}
	speakers := r.Speakers
	if speakers == nil {
		speakers = []models.TelemetrySpeaker{}
	}
	speakersJSON, err := json.Marshal(speakers)
	if err != nil {
		return fmt.Errorf("marshal speakers: %w", err)
	}

	const q = `
INSERT INTO telemetry_reports (
    install_id, server_version, server_os, server_arch,
    provider_kind, stt_kind, tts_kind, kws_mode,
    catalog_plugins, speakers, first_seen_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10::jsonb, NOW(), NOW())
ON CONFLICT (install_id) DO UPDATE SET
    server_version  = EXCLUDED.server_version,
    server_os       = EXCLUDED.server_os,
    server_arch     = EXCLUDED.server_arch,
    provider_kind   = EXCLUDED.provider_kind,
    stt_kind        = EXCLUDED.stt_kind,
    tts_kind        = EXCLUDED.tts_kind,
    kws_mode        = EXCLUDED.kws_mode,
    catalog_plugins = EXCLUDED.catalog_plugins,
    speakers        = EXCLUDED.speakers,
    updated_at      = NOW()
`
	if _, err := p.GetConnection(ctx).Exec(ctx, q,
		r.InstallID, r.ServerVersion, r.ServerOS, r.ServerArch,
		r.ProviderKind, r.STTKind, r.TTSKind, r.KWSMode,
		pluginsJSON, speakersJSON,
	); err != nil {
		return fmt.Errorf("upsert telemetry report: %w", err)
	}
	return nil
}

// ListTelemetryReportsSince returns all anonymous reports updated at or after
// since.
func (p *psql) ListTelemetryReportsSince(ctx context.Context, since time.Time) ([]models.TelemetryReport, error) {
	const q = `
SELECT install_id, server_version, server_os, server_arch,
       provider_kind, stt_kind, tts_kind, kws_mode,
       catalog_plugins, speakers, updated_at
FROM telemetry_reports
WHERE updated_at >= $1
`
	rows, err := p.GetConnection(ctx).Query(ctx, q, since.UTC())
	if err != nil {
		return nil, fmt.Errorf("query telemetry reports: %w", err)
	}
	defer rows.Close()

	var out []models.TelemetryReport
	for rows.Next() {
		var r models.TelemetryReport
		var pluginsJSON, speakersJSON []byte
		if err := rows.Scan(
			&r.InstallID, &r.ServerVersion, &r.ServerOS, &r.ServerArch,
			&r.ProviderKind, &r.STTKind, &r.TTSKind, &r.KWSMode,
			&pluginsJSON, &speakersJSON, &r.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan telemetry report: %w", err)
		}
		_ = json.Unmarshal(pluginsJSON, &r.CatalogPlugins)
		_ = json.Unmarshal(speakersJSON, &r.Speakers)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate telemetry reports: %w", err)
	}
	return out, nil
}
