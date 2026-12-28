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

package adapters

import (
	"context"
	"time"

	"github.com/yawaflua/marusya-gemini/registry/backend/internal/models"
)

// TelemetryStore persists and queries anonymous server telemetry snapshots.
type TelemetryStore interface {
	UpsertTelemetryReport(ctx context.Context, report models.TelemetryReport) error
	ListTelemetryReportsSince(ctx context.Context, since time.Time) ([]models.TelemetryReport, error)
}
