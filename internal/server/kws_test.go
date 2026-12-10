// Copyright 2026 The Marusya-Gemini Authors.
// SPDX-License-Identifier: Apache-2.0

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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/models"
	"github.com/yawaflua/marusya-gemini/internal/transport"
)

func fakeModel(payload string) []byte {
	b := []byte{0, 0, 0, 0, 'T', 'F', 'L', '3'}
	return append(b, payload...)
}

func TestKWSModelUploadAndServe(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "kws-linux-arm64"), []byte("ELF-fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, "kws", "model.bin")
	srv := New(Config{
		Provider: &toolProvider{}, Logger: slog.New(slog.DiscardHandler), Language: "ru-RU",
		PanelPassword: "pw", AuthToken: "tok", AgentDir: agentDir, KWSModelFile: modelPath,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	jar, _ := cookiejar.New(nil)
	e := &panelEnv{t: t, srv: srv, ts: ts, client: &http.Client{Jar: jar}}
	e.login()

	upload := func(content []byte) (int, map[string]any) {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "model.bin")
		fw.Write(content)
		mw.Close()
		req, _ := http.NewRequest("POST", ts.URL+"/panel/api/kws/model", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set(csrfHeader, "1")
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	if code, _ := upload([]byte("not a tflite model")); code != http.StatusBadRequest {
		t.Errorf("bad magic upload = %d, want 400", code)
	}

	content := fakeModel("the-stock-model")
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	if code, out := upload(content); code != http.StatusOK || out["sha256"] != sha {
		t.Fatalf("upload = %d %v, want 200 sha256=%s", code, out, sha)
	}
	if got, err := os.ReadFile(modelPath); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("stored model = %q, %v", got, err)
	}

	if code, out := e.do("GET", "/panel/api/kws", nil, false); code != http.StatusOK ||
		out["model_present"] != true || out["model_sha256"] != sha || out["binary_present"] != true {
		t.Errorf("status = %d %v", code, out)
	}

	// The model endpoint needs the device token and speaks ETag.
	get := func(path, inm string) (int, []byte, string) {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer tok")
		if inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b, resp.Header.Get("ETag")
	}
	if code, _, _ := get("/v1/kws/model", ""); code != http.StatusOK {
		t.Fatalf("GET model = %d", code)
	}
	if code, b, etag := get("/v1/kws/model", ""); code != http.StatusOK || !bytes.Equal(b, content) || etag != `"`+sha+`"` {
		t.Errorf("GET model = %d etag=%s body=%q", code, etag, b[:min(8, len(b))])
	}
	if code, _, _ := get("/v1/kws/model", `"`+sha+`"`); code != http.StatusNotModified {
		t.Errorf("GET model If-None-Match = %d, want 304", code)
	}
	if code, b, _ := get("/v1/kws/arm64", ""); code != http.StatusOK || string(b) != "ELF-fake" {
		t.Errorf("GET binary = %d %q", code, b)
	}

	req, _ := http.NewRequest("GET", ts.URL+"/v1/kws/model", nil)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET model without token = %d, want 401", resp.StatusCode)
	}
}

// With KWSEnabled the server must not open a wake stream for the device:
// idle audio stays on the speaker.
func TestKWSEnabledDisablesServerWake(t *testing.T) {
	spot := &fakeSpotter{configs: make(chan []string, 4), audio: make(chan int, 64), fire: make(chan string, 1)}
	sp := httptest.NewServer(spot)
	defer sp.Close()
	srv := New(Config{
		Provider: &toolProvider{}, Logger: slog.New(slog.DiscardHandler), Language: "ru-RU",
		WakeURL: "ws" + strings.TrimPrefix(sp.URL, "http"), WakeWords: "антон",
		KWSEnabled: true,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := transport.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+transport.Path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close("done")
	if err := conn.Send(ctx, &models.Message{Type: models.TypeHello, Hello: &models.Hello{
		ProtocolVersion: models.ProtocolVersion, DeviceID: "d", InputFormat: models.DeviceInputFormat,
		Features: []models.Feature{models.FeatureServerWake},
	}}); err != nil {
		t.Fatal(err)
	}
	f, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if f.Message == nil || f.Message.Type != models.TypeReady {
		t.Fatalf("first message = %+v", f.Message)
	}
	if f.Message.Ready.KWS == nil || !f.Message.Ready.KWS.Enabled {
		t.Errorf("Ready.KWS = %+v, want enabled", f.Message.Ready.KWS)
	}

	select {
	case kws := <-spot.configs:
		t.Errorf("spotter got keywords %q with KWS enabled", kws)
	case <-time.After(400 * time.Millisecond):
	}
	if ds := srv.Devices(); len(ds) != 1 || ds[0].Wake != "" {
		t.Errorf("devices = %+v, want no server wake", ds)
	}
}

func TestKWSEnabledSettingsRoundTrip(t *testing.T) {
	file := filepath.Join(t.TempDir(), "settings.json")
	mk := func(envKWS bool) *Server {
		return New(Config{
			Provider: &toolProvider{}, Logger: slog.New(slog.DiscardHandler), Language: "ru-RU",
			SettingsFile: file, KWSEnabled: envKWS,
		})
	}

	// Env default on, no settings file: stays on.
	if s := mk(true).Settings(); !s.KWSEnabled {
		t.Error("env KWSEnabled lost with no settings file")
	}

	// Panel turns it on (env off), survives a restart via the file.
	s := mk(false)
	n := s.Settings()
	n.KWSEnabled = true
	if _, err := s.UpdateSettings(n); err != nil {
		t.Fatal(err)
	}
	if s2 := mk(false); !s2.Settings().KWSEnabled {
		t.Error("KWSEnabled from settings file lost")
	}

	// Turning it back off also persists, even against an env-side true:
	// the writer must be an instance started with KWSEnabled on.
	sOn := mk(true)
	n = sOn.Settings()
	n.KWSEnabled = false
	if _, err := sOn.UpdateSettings(n); err != nil {
		t.Fatal(err)
	}
	if s3 := mk(true); s3.Settings().KWSEnabled {
		t.Error("explicit KWSEnabled=false in settings file ignored")
	}
}
