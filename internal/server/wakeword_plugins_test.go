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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/models"
)

const (
	kwsPluginManifest = `{"id":"kws","name":"KWS","version":"1.0.0","agent":{"wakeword":{"command":["./run.sh"]}},"config":{"sp_threshold":0.2},"assets":[{"name":"model.bin","label":"Model","max_mb":8,"optional":true}]}`
	owwPluginManifest = `{"id":"oww","name":"OWW","version":"1.0.0","wakeword":{"command":["./oww"]}}`
)

func uploadPluginAsset(t *testing.T, e *panelEnv, pluginID, assetName string, data []byte) (int, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", assetName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	mw.Close()
	req, err := http.NewRequest("POST", e.ts.URL+"/panel/api/plugins/"+pluginID+"/assets/"+assetName, &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(csrfHeader, "1")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func TestWakeWordPluginSinglePerSpeakerAssetsAndConfig(t *testing.T) {
	cat := &fakeCatalog{
		slug:        "kws",
		version:     "1.0.0",
		environment: "PLUGIN_ENVIRONMENT_AGENT",
		archive:     zipOf(t, map[string]string{"kws/plugin.json": kwsPluginManifest, "kws/run.sh": "#!/bin/sh\n"}),
	}
	e, _ := newCatalogEnv(t, cat)
	conn := dialCatalogSpeaker(t, e, "kitchen", models.FeaturePlugins, models.FeatureCatalogPlugins, models.FeatureWakeWordPlugins)
	readCatalogPlugins(t, conn, func(l []models.CatalogPlugin) bool { return len(l) == 0 })

	// Install first wakeword plugin (kws).
	code, out := e.do("POST", "/panel/api/catalog/speakers/kitchen", map[string]string{"project_id": "p1"}, true)
	if code != 200 {
		t.Fatalf("install kws = %d %v", code, out)
	}
	l := readCatalogPlugins(t, conn, func(l []models.CatalogPlugin) bool { return len(l) == 1 })
	if !l[0].WakeWord || l[0].ID != "kws" {
		t.Fatalf("plugin = %+v, want wakeword kws", l[0])
	}

	// Installing a second wakeword plugin on the same speaker must fail with 409 Conflict.
	cat.slug = "oww"
	cat.archive = zipOf(t, map[string]string{"oww/plugin.json": owwPluginManifest, "oww/oww": "#!/bin/sh\n"})
	code, out = e.do("POST", "/panel/api/catalog/speakers/kitchen", map[string]string{"project_id": "p1"}, true)
	if code != http.StatusConflict {
		t.Fatalf("second wakeword install = %d %v, want 409", code, out)
	}

	// Update shared speaker plugin config -> pushed to speaker.
	code, _ = e.do("PUT", "/panel/api/plugins/kws/config", map[string]any{"sp_threshold": 0.3}, true)
	if code != 200 {
		t.Fatalf("PUT config = %d", code)
	}
	l = readCatalogPlugins(t, conn, func(l []models.CatalogPlugin) bool {
		return len(l) == 1 && strings.Contains(string(l[0].Config), "0.3")
	})

	// Upload asset model.bin -> pushed in CatalogPlugin.Assets and served at /v1/plugins/kws/assets/model.bin.
	modelBytes := []byte("TFL3-payload")
	sum := sha256.Sum256(modelBytes)
	wantSHA := hex.EncodeToString(sum[:])
	code, _ = uploadPluginAsset(t, e, "kws", "model.bin", modelBytes)
	if code != 200 {
		t.Fatalf("upload asset = %d", code)
	}
	l = readCatalogPlugins(t, conn, func(l []models.CatalogPlugin) bool {
		return len(l) == 1 && len(l[0].Assets) == 1 && l[0].Assets[0].SHA256 == wantSHA
	})
	resp, err := http.Get(e.ts.URL + l[0].Assets[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(gotBody) != string(modelBytes) {
		t.Fatalf("GET asset = %d %q", resp.StatusCode, gotBody)
	}

	// Delete asset -> pushed with empty Assets list.
	code, _ = e.do("DELETE", "/panel/api/plugins/kws/assets/model.bin", nil, true)
	if code != 200 {
		t.Fatalf("DELETE asset = %d", code)
	}
	readCatalogPlugins(t, conn, func(l []models.CatalogPlugin) bool {
		return len(l) == 1 && len(l[0].Assets) == 0
	})
}

func TestLocalWakeMessageGatesServerWake(t *testing.T) {
	wakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "stub", http.StatusServiceUnavailable)
	}))
	defer wakeSrv.Close()

	srv := New(Config{
		Provider:      &toolProvider{},
		Logger:        slog.New(slog.DiscardHandler),
		Language:      "ru-RU",
		PanelPassword: "pw",
		WakeURL:       "ws" + strings.TrimPrefix(wakeSrv.URL, "http"),
		WakeWords:     "маруся",
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	jar, _ := cookiejar.New(nil)
	e := &panelEnv{t: t, srv: srv, ts: ts, client: &http.Client{Jar: jar}}
	e.login()

	conn := dialCatalogSpeaker(t, e, "room", models.FeatureServerWake, models.FeatureWakeWordPlugins)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Wait for DeviceInfo to exist with serverWake enabled (wake != "").
	dev := e.waitDevice()
	if dev.LocalWake != nil {
		t.Fatalf("initial LocalWake = %+v, want nil", dev.LocalWake)
	}

	// Agent reports local_wake active=true -> serverWake turns off.
	if err := conn.Send(ctx, &models.Message{
		Type:      models.TypeLocalWake,
		LocalWake: &models.LocalWakeState{Active: true, Source: "plugin:kws"},
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ds := e.srv.Devices()
		if len(ds) == 1 && ds[0].LocalWake != nil && ds[0].LocalWake.Active && ds[0].Wake == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	ds := e.srv.Devices()
	if len(ds) != 1 || ds[0].LocalWake == nil || !ds[0].LocalWake.Active || ds[0].Wake != "" {
		t.Fatalf("after local_wake active=true: devices = %+v", ds)
	}

	// Agent reports local_wake failure (active=false, error) -> error surfaced and serverWake re-enabled.
	if err := conn.Send(ctx, &models.Message{
		Type:      models.TypeLocalWake,
		LocalWake: &models.LocalWakeState{Active: false, Source: "plugin:kws", Error: "нет model.bin"},
	}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ds = e.srv.Devices()
		if len(ds) == 1 && ds[0].LocalWake != nil && !ds[0].LocalWake.Active && ds[0].LocalWake.Error == "нет model.bin" && ds[0].Wake != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ds[0].LocalWake == nil || ds[0].LocalWake.Active || ds[0].LocalWake.Error != "нет model.bin" || ds[0].Wake == "" {
		t.Fatalf("after local_wake failure: device = %+v", ds[0])
	}
}
