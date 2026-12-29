// Copyright 2026 The Marusya-Gemini Authors.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/models"
	"github.com/yawaflua/marusya-gemini/internal/selfupdate"
)

// On-device wake word (see models.KWSInfo): the server offers the kws
// spotter binary and the panel-uploaded model; the agent downloads both
// into KWSFilesDir and runs the spotter locally, so idle microphone
// audio never leaves the speaker. The conf-level MARUSYA_WAKE_COMMAND
// spotter keeps working independently.

const (
	// Same bound as the agent self-update download.
	kwsBinaryMax       = 128 << 20
	kwsModelMax        = 16 << 20
	kwsDownloadTimeout = 5 * time.Minute
)

// kwsDir is where the spotter binary and model live on the speaker.
// Defaults to tmpfs alongside the agent binary to avoid wearing or filling
// the speaker's small flash partition.
func (a *Agent) kwsDir() string {
	if a.cfg.KWSFilesDir != "" {
		return a.cfg.KWSFilesDir
	}
	return "/tmp/marusya/kws"
}

func (a *Agent) cancelKWSDownload() {
	a.kwsMu.Lock()
	if a.kwsCancel != nil {
		a.kwsCancel()
		a.kwsCancel = nil
	}
	a.kwsMu.Unlock()
}

// applyKWS reacts to the deprecated KWS offer in Ready: enabled downloads the
// spotter files and starts the local detector unless a wakeword plugin is
// installed (plugins take priority over the legacy offer).
func (a *Agent) applyKWS(ctx context.Context, info *models.KWSInfo) {
	if a.cfg.KWSSwitch == nil {
		return
	}

	var cp *models.KWSInfo
	if info != nil {
		v := *info
		cp = &v
	}
	a.kwsMu.Lock()
	a.kwsOffer = cp
	a.kwsCtx = ctx
	a.kwsMu.Unlock()

	if _, hasPlugin := a.wakeWordPlugin(); hasPlugin {
		a.cancelKWSDownload()
		return
	}
	if cp == nil || !cp.Enabled {
		a.cancelKWSDownload()
		a.cfg.KWSSwitch.Set(nil, "")
		return
	}
	a.startKWSDownload(ctx, cp)
}

func (a *Agent) startKWSDownload(ctx context.Context, info *models.KWSInfo) {
	a.kwsMu.Lock()
	if a.kwsCancel != nil {
		a.kwsCancel()
		a.kwsCancel = nil
	}
	dctx, cancel := context.WithTimeout(ctx, kwsDownloadTimeout)
	a.kwsCancel = cancel
	a.kwsMu.Unlock()

	dir := a.kwsDir()
	bin := filepath.Join(dir, "kws")
	model := filepath.Join(dir, "model.bin")
	go func() {
		defer cancel()
		binSHA, modelSHA, err := a.ensureKWSFiles(dctx, dir, info)
		if err != nil {
			if dctx.Err() == nil {
				a.log.Error("on-device wake word: cannot prepare spotter", "err", err)
			}
			return
		}
		if dctx.Err() != nil {
			return
		}
		if _, hasPlugin := a.wakeWordPlugin(); hasPlugin {
			return
		}
		a.cfg.KWSSwitch.Set(
			[]string{bin, "detect", "--rate", "16000", "--sp-threshold", "0.2", "--model", model},
			binSHA+":"+modelSHA,
		)
		a.log.Info("on-device wake word enabled", "binary", bin, "binary_sha256", binSHA[:min(12, len(binSHA))], "model_sha256", modelSHA[:min(12, len(modelSHA))])
	}()
}

func (a *Agent) ensureKWSFiles(ctx context.Context, dir string, info *models.KWSInfo) (binSHA, modelSHA string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	binURL, err := kwsURL(a.cfg.ServerURL, "/v1/kws/"+runtime.GOARCH)
	if err != nil {
		return "", "", err
	}
	binSHA, err = fetchKWSFile(ctx, binURL, filepath.Join(dir, "kws"), a.cfg.Token, "", kwsBinaryMax, 0o755)
	if err != nil {
		return "", "", fmt.Errorf("kws binary: %w", err)
	}
	modelURL, err := kwsURL(a.cfg.ServerURL, "/v1/kws/model")
	if err != nil {
		return "", "", err
	}
	modelSHA, err = fetchKWSFile(ctx, modelURL, filepath.Join(dir, "model.bin"), a.cfg.Token,
		info.ModelSHA256, kwsModelMax, 0o644)
	if err != nil {
		return "", "", fmt.Errorf("kws model: %w", err)
	}
	return binSHA, modelSHA, nil
}

// kwsURL derives a kws file URL from the stream URL, like
// [selfupdate.AgentURL]: ws://host:8080/v1/stream -> http://host:8080/v1/kws/...
func kwsURL(streamURL, suffix string) (string, error) {
	u, err := url.Parse(streamURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return "", fmt.Errorf("kws: unsupported scheme %q", u.Scheme)
	}
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1/stream") + suffix
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}

// fetchKWSFile downloads url to dest unless dest already has the wanted
// hash (or the server answers 304 to our ETag). The download is verified
// against the response ETag and, when set, wantSHA, and lands atomically.
// It returns the verified SHA-256 hex digest of dest on disk.
func fetchKWSFile(ctx context.Context, url, dest, token, wantSHA string, maxBytes int64, perm os.FileMode) (string, error) {
	have := ""
	if _, err := os.Stat(dest); err == nil {
		if h, err := selfupdate.FileHash(dest); err == nil {
			have = h
		}
	}
	if wantSHA != "" && have == wantSHA {
		return have, nil
	}

	client := &http.Client{Timeout: kwsDownloadTimeout}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return "", err
		}
		if have != "" {
			req.Header.Set("If-None-Match", selfupdate.ETag(have))
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		switch resp.StatusCode {
		case http.StatusNotModified:
			resp.Body.Close()
			if wantSHA == "" || have == wantSHA {
				return have, nil
			}
			have = "" // server file differs from the advertised hash: refetch plainly
			continue
		case http.StatusOK:
		default:
			resp.Body.Close()
			return "", fmt.Errorf("%s: %s", url, resp.Status)
		}

		tmp, err := os.CreateTemp(filepath.Dir(dest), ".kws-*")
		if err != nil {
			resp.Body.Close()
			return "", err
		}
		tmpPath := tmp.Name()
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxBytes+1))
		resp.Body.Close()
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(tmpPath)
			return "", err
		}
		got := hex.EncodeToString(h.Sum(nil))
		if etag := strings.Trim(resp.Header.Get("ETag"), `"`); etag != "" && etag != got {
			os.Remove(tmpPath)
			return "", fmt.Errorf("%s: download is corrupt: sha256 %s, want %s", url, got, etag)
		}
		if wantSHA != "" && got != wantSHA {
			os.Remove(tmpPath)
			return "", fmt.Errorf("%s: download is corrupt: sha256 %s, want %s", url, got, wantSHA)
		}
		if n == 0 || n > maxBytes {
			os.Remove(tmpPath)
			return "", fmt.Errorf("%s: bad size %d", url, n)
		}
		if err := os.Chmod(tmpPath, perm); err != nil {
			os.Remove(tmpPath)
			return "", err
		}
		if err := os.Rename(tmpPath, dest); err != nil {
			os.Remove(tmpPath)
			return "", err
		}
		return got, nil
	}
	return "", fmt.Errorf("%s: stale cache", url)
}
