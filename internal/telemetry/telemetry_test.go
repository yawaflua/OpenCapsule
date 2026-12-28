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

package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestLoadOrCreateIDPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry-id")
	id1 := LoadOrCreateID(path)
	if len(id1) != 36 {
		t.Fatalf("unexpected uuid %q", id1)
	}
	id2 := LoadOrCreateID(path)
	if id1 != id2 {
		t.Fatalf("id not persisted: %q != %q", id1, id2)
	}
}

func TestReporterSendOnce(t *testing.T) {
	var got Report
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	rep := &Reporter{
		URL: srv.URL,
		Build: func() Report {
			return Report{
				InstallID:     "11111111-1111-4111-8111-111111111111",
				ServerVersion: "1.5.0",
				ProviderKind:  "gemini",
				KWSMode:       "on_device",
				Speakers:      []SpeakerReport{{HardwareModel: "VK Capsula Mini", Board: "vk,capsula-mini"}},
			}
		},
	}
	if err := rep.SendOnce(context.Background()); err != nil {
		t.Fatalf("SendOnce: %v", err)
	}
	if got.InstallID != "11111111-1111-4111-8111-111111111111" || len(got.Speakers) != 1 || got.Speakers[0].Board != "vk,capsula-mini" {
		t.Fatalf("unexpected report: %+v", got)
	}
}
