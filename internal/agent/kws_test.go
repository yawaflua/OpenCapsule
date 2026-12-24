// Copyright 2026 The Marusya-Gemini Authors.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/models"
	wwexec "github.com/yawaflua/marusya-gemini/internal/wakeword/exec"
)

func kwsTestServer(t *testing.T, content []byte, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	sum := sha256.Sum256(content)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Write(content)
	}))
}

func TestFetchKWSFile(t *testing.T) {
	content := []byte("fake-spotter-binary")
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	var hits atomic.Int32
	ts := kwsTestServer(t, content, &hits)
	defer ts.Close()

	dest := filepath.Join(t.TempDir(), "kws")
	ctx := context.Background()
	gotSHA, err := fetchKWSFile(ctx, ts.URL, dest, "tok", "", kwsBinaryMax, 0o755)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if gotSHA != sha {
		t.Errorf("returned sha = %q, want %q", gotSHA, sha)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != string(content) {
		t.Fatalf("downloaded = %q, %v", got, err)
	}
	if fi, _ := os.Stat(dest); fi.Mode().Perm() != 0o755 {
		t.Errorf("perm = %v, want 0755", fi.Mode().Perm())
	}

	// Already current: no second download.
	gotSHA, err = fetchKWSFile(ctx, ts.URL, dest, "tok", sha, kwsBinaryMax, 0o755)
	if err != nil {
		t.Fatalf("fetch current: %v", err)
	}
	if gotSHA != sha {
		t.Errorf("cached sha = %q, want %q", gotSHA, sha)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1 (no refetch)", n)
	}

	// A wanted hash the server does not have is an error, not a silent pass.
	if _, err := fetchKWSFile(ctx, ts.URL, dest, "tok", "deadbeef", kwsBinaryMax, 0o755); err == nil {
		t.Error("fetch with wrong wantSHA succeeded")
	}
}

func TestFetchKWSFileNotFound(t *testing.T) {
	ts := httptest.NewServer(http.NotFoundHandler())
	defer ts.Close()
	dest := filepath.Join(t.TempDir(), "kws")
	if _, err := fetchKWSFile(context.Background(), ts.URL, dest, "", "", kwsBinaryMax, 0o755); err == nil {
		t.Error("fetch from 404 server succeeded")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Errorf("dest exists after failed fetch: %v", err)
	}
}

func TestKWSURL(t *testing.T) {
	for stream, want := range map[string]string{
		"ws://localhost:8080/v1/stream":          "http://localhost:8080/v1/kws/arm64",
		"wss://example.com:8443/v1/stream":       "https://example.com:8443/v1/kws/arm64",
		"ws://192.168.1.5:8080/prefix/v1/stream": "http://192.168.1.5:8080/prefix/v1/kws/arm64",
	} {
		got, err := kwsURL(stream, "/v1/kws/arm64")
		if err != nil || got != want {
			t.Errorf("kwsURL(%q) = %q, %v; want %q", stream, got, err, want)
		}
	}
}

func TestApplyKWSCancelsInFlightOnDisable(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer ts.Close()

	a := &Agent{
		cfg: Config{
			ServerURL:   ts.URL + "/v1/stream",
			KWSSwitch:   wwexec.NewSwitchable(0, nil),
			KWSFilesDir: t.TempDir(),
		},
		log: slog.New(slog.DiscardHandler),
	}

	ctx := context.Background()
	a.applyKWS(ctx, &models.KWSInfo{Enabled: true})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}

	a.applyKWS(ctx, &models.KWSInfo{Enabled: false})
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("disabling KWS did not cancel in-flight download")
	}
}
