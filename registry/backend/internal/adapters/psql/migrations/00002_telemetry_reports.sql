-- +goose Up
CREATE TABLE telemetry_reports (
    install_id TEXT PRIMARY KEY,
    server_version TEXT NOT NULL DEFAULT '',
    server_os TEXT NOT NULL DEFAULT '',
    server_arch TEXT NOT NULL DEFAULT '',
    provider_kind TEXT NOT NULL DEFAULT '',
    stt_kind TEXT NOT NULL DEFAULT '',
    tts_kind TEXT NOT NULL DEFAULT '',
    kws_mode TEXT NOT NULL DEFAULT '',
    catalog_plugins JSONB NOT NULL DEFAULT '[]'::JSONB,
    speakers JSONB NOT NULL DEFAULT '[]'::JSONB,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX telemetry_reports_updated_at_idx
    ON telemetry_reports (updated_at DESC);

-- +goose Down
DROP TABLE IF EXISTS telemetry_reports;
