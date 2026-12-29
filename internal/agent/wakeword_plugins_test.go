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

package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/models"
	"github.com/yawaflua/marusya-gemini/internal/plugin"
	"github.com/yawaflua/marusya-gemini/internal/wakeword"
	wwexec "github.com/yawaflua/marusya-gemini/internal/wakeword/exec"
)

func makePluginZip(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		fh := &zip.FileHeader{Name: name, Method: zip.Deflate}
		if strings.HasSuffix(name, ".sh") {
			fh.SetMode(0o755)
		} else {
			fh.SetMode(0o644)
		}
		w, err := zw.CreateHeader(fh)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	sum := sha512.Sum512(b)
	return b, hex.EncodeToString(sum[:])
}

func TestWakeWordPluginSyncAssetsConfigAndPriority(t *testing.T) {
	manifest := `{
		"id": "kws",
		"version": "1.0.0",
		"agent": {"wakeword": {"command": ["./run.sh"], "env": {"KWS_SP": "{{sp_threshold}}"}}},
		"config": {"sp_threshold": 0.2},
		"assets": [{"name": "model.bin", "max_mb": 8, "optional": true}]
	}`
	runSh := "#!/bin/sh\nset -eu\n[ -f \"./model.bin\" ] || { echo 'missing model.bin' >&2; exit 1; }\necho '{\"event\":\"ready\"}'\ncat >/dev/null\n"
	archive, sum512 := makePluginZip(t, map[string]string{
		"plugin.json": manifest,
		"run.sh":      runSh,
	})
	modelData := []byte("TFL3-test-model")
	modelSum := sha256.Sum256(modelData)
	modelSHA := hex.EncodeToString(modelSum[:])

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/plugins/kws":
			w.Write(archive)
		case "/v1/plugins/kws/assets/model.bin":
			w.Header().Set("ETag", `"`+modelSHA+`"`)
			w.Write(modelData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	pluginsDir := t.TempDir()
	sw := wwexec.NewSwitchable(0, nil)
	sw.ReadyGrace = 50 * time.Millisecond
	a := New(Config{
		DeviceID:   "mini",
		ServerURL:  "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/stream",
		PluginsDir: pluginsDir,
		KWSSwitch:  sw,
	}, nil, Deps{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	audio := make(chan []byte, 4)
	wakes := make(chan wakeword.Detection, 4)
	go sw.Run(ctx, audio, wakes)

	// 1. Sync wakeword plugin WITH model.bin asset and custom config.
	a.syncCatalog(ctx, []models.CatalogPlugin{{
		ID:       "kws",
		Version:  "1.0.0",
		SHA512:   sum512,
		Path:     "/v1/plugins/kws",
		WakeWord: true,
		Config:   json.RawMessage(`{"sp_threshold":0.35}`),
		Assets: []models.CatalogAsset{{
			Name:   "model.bin",
			SHA256: modelSHA,
			Path:   "/v1/plugins/kws/assets/model.bin",
		}},
	}})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st := a.localWakeState(); st != nil && st.Active && st.Source == "plugin:kws" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := a.localWakeState()
	if st == nil || !st.Active || st.Source != "plugin:kws" {
		t.Fatalf("localWakeState = %+v, want active plugin:kws", st)
	}

	// Verify synced config and asset on disk.
	if b, err := os.ReadFile(filepath.Join(pluginsDir, "kws", "model.bin")); err != nil || string(b) != string(modelData) {
		t.Fatalf("synced model.bin = %q, err=%v", b, err)
	}
	if cfg := plugin.ReadPluginConfig(filepath.Join(pluginsDir, "kws"), nil); !strings.Contains(string(cfg), "0.35") {
		t.Fatalf("synced config = %s", cfg)
	}

	// 2. Deprecated Ready.KWS offer must NOT override an installed wakeword plugin.
	a.applyKWS(ctx, &models.KWSInfo{Enabled: true, ModelSHA256: "deadbeef"})
	time.Sleep(50 * time.Millisecond)
	if st := a.localWakeState(); st == nil || !st.Active || st.Source != "plugin:kws" {
		t.Fatalf("Ready.KWS overrode wakeword plugin: %+v", st)
	}

	// 3. Deleting the asset on the server removes model.bin and causes spotter to report error (active=false).
	a.syncCatalog(ctx, []models.CatalogPlugin{{
		ID:       "kws",
		Version:  "1.0.0",
		SHA512:   sum512,
		Path:     "/v1/plugins/kws",
		WakeWord: true,
		Config:   json.RawMessage(`{"sp_threshold":0.35}`),
		Assets:   nil,
	}})
	if _, err := os.Stat(filepath.Join(pluginsDir, "kws", "model.bin")); !os.IsNotExist(err) {
		t.Fatalf("expected model.bin to be deleted, stat err = %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st := a.localWakeState(); st != nil && !st.Active && strings.Contains(st.Error, "missing model.bin") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := a.localWakeState(); st == nil || st.Active || !strings.Contains(st.Error, "missing model.bin") {
		t.Fatalf("after asset removal localWakeState = %+v", st)
	}
}
