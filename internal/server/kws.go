// Copyright 2026 The Marusya-Gemini Authors.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/models"
	"github.com/yawaflua/marusya-gemini/internal/selfupdate"
)

// On-device wake word (kws): the server serves the spotter binary (from
// AgentDir, next to the agent binaries) and the panel-uploaded TFLite
// model to the speakers, which run the spotter locally — see
// models.KWSInfo and examples/plugins/kws. Uploads land in Config.KWSModelFile.

const maxKWSModel = 8 << 20 // the stock model is ~1.2 MB; leave headroom

// kwsStatus is the panel-facing view of the on-device wake word.
type kwsStatus struct {
	Enabled       bool   `json:"enabled"`
	ModelPresent  bool   `json:"model_present"`
	ModelSHA256   string `json:"model_sha256,omitempty"`
	ModelSize     int64  `json:"model_size,omitempty"`
	ModelModified string `json:"model_modified,omitempty"`
	// BinaryPresent reports the arm64 spotter binary next to the agent
	// binaries (speakers are arm64; that is the only build shipped).
	BinaryPresent bool `json:"binary_present"`
}

func (s *Server) kwsBinaryPresent() bool {
	if s.cfg.AgentDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(s.cfg.AgentDir, "kws-linux-arm64"))
	return err == nil
}

func (s *Server) kwsStatus() kwsStatus {
	st := kwsStatus{
		Enabled:       s.Settings().KWSEnabled,
		BinaryPresent: s.kwsBinaryPresent(),
	}
	if p := s.cfg.KWSModelFile; p != "" {
		if fi, err := os.Stat(p); err == nil {
			st.ModelPresent = true
			st.ModelSize = fi.Size()
			st.ModelModified = fi.ModTime().UTC().Format(time.RFC3339)
			if h, err := s.kwsHashes.get(p); err == nil {
				st.ModelSHA256 = h
			}
		}
	}
	return st
}

// kwsModelSHA is the hash of the uploaded model, "" when there is none.
func (s *Server) kwsModelSHA() string {
	if s.cfg.KWSModelFile == "" {
		return ""
	}
	h, err := s.kwsHashes.get(s.cfg.KWSModelFile)
	if err != nil {
		return ""
	}
	return h
}

// kwsReady reports whether on-device KWS is enabled and both the spotter
// binary and the model are present on the server.
func (s *Server) kwsReady() bool {
	return s.Settings().KWSEnabled && s.kwsBinaryPresent() && s.kwsModelSHA() != ""
}

// kwsInfoFor fills models.Ready.KWS for a freshly connected device. Older
// agents without FeatureOnDeviceKWS receive nil.
func (s *Server) kwsInfoFor(d *deviceSession) *models.KWSInfo {
	if !d.supportsFeature(models.FeatureOnDeviceKWS) {
		return nil
	}
	sha := s.kwsModelSHA()
	return &models.KWSInfo{
		Enabled:     s.Settings().KWSEnabled && s.kwsBinaryPresent() && sha != "",
		ModelSHA256: sha,
	}
}

// kickKWSDevices asks every KWS-capable speaker to reconnect (once idle) so
// agents pick up the current KWS offer or updated model right away without
// cutting off an active turn.
func (s *Server) kickKWSDevices(reason string) {
	for _, d := range s.sessions() {
		if d.supportsFeature(models.FeatureOnDeviceKWS) {
			d.reconnectWhenIdle(reason)
		}
	}
}

// serveKWSFile serves path with its SHA-256 as the ETag, mirroring
// handleAgent: devices revalidate with If-None-Match on every connect.
func (s *Server) serveKWSFile(w http.ResponseWriter, r *http.Request, path, what string) {
	if !s.authorizedDevice(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	hash, err := s.kwsHashes.get(path)
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	etag := selfupdate.ETag(hash)
	if r.Header.Get("If-None-Match") == etag {
		s.cfg.Logger.Debug(what+" up to date", "arch", r.PathValue("arch"), "remote", r.RemoteAddr)
	} else {
		s.cfg.Logger.Info("serving "+what, "remote", r.RemoteAddr, "sha256", hash[:12])
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, path)
}

// handleKWSBinary serves kws-linux-{arch} from AgentDir.
func (s *Server) handleKWSBinary(w http.ResponseWriter, r *http.Request) {
	arch := r.PathValue("arch")
	if !archRE.MatchString(arch) {
		http.Error(w, "invalid architecture", http.StatusBadRequest)
		return
	}
	s.serveKWSFile(w, r, filepath.Join(s.cfg.AgentDir, "kws-linux-"+arch), "kws binary")
}

// handleKWSModel serves the panel-uploaded wake word model.
func (s *Server) handleKWSModel(w http.ResponseWriter, r *http.Request) {
	s.serveKWSFile(w, r, s.cfg.KWSModelFile, "kws model")
}

func (s *Server) handleKWSStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.kwsStatus())
}

// handleKWSUpload stores a panel-uploaded model (multipart field "file").
// Only the TFLite signature is checked — which keyword the model spots is
// the model's own business.
func (s *Server) handleKWSUpload(w http.ResponseWriter, r *http.Request) {
	path := s.cfg.KWSModelFile
	if path == "" {
		writeError(w, http.StatusServiceUnavailable,
			errors.New("хранение модели wake word не настроено (MARUSYA_KWS_MODEL_FILE пуст)"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxKWSModel+(1<<20))
	f, _, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("нужен файл в поле file: %w", err))
		return
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxKWSModel+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("не удалось прочитать файл: %w", err))
		return
	}
	if len(b) > maxKWSModel {
		writeError(w, http.StatusBadRequest,
			fmt.Errorf("модель больше %d МБ", maxKWSModel>>20))
		return
	}
	if len(b) < 8 || string(b[4:8]) != "TFL3" {
		writeError(w, http.StatusBadRequest,
			errors.New("файл не похож на TFLite-модель (нет сигнатуры TFL3)"))
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("не удалось создать каталог модели: %w", err))
		return
	}
	tmp, err := os.CreateTemp(dir, ".model-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("не удалось сохранить модель: %w", err))
		return
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		writeError(w, http.StatusInternalServerError, fmt.Errorf("не удалось сохранить модель: %w", err))
		return
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		writeError(w, http.StatusInternalServerError, fmt.Errorf("не удалось сохранить модель: %w", err))
		return
	}
	if err := tmp.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("не удалось сохранить модель: %w", err))
		return
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("не удалось сохранить модель: %w", err))
		return
	}
	s.kwsHashes.invalidate(path)
	sum := sha256.Sum256(b)
	sha := hex.EncodeToString(sum[:])
	s.cfg.Logger.Info("kws model uploaded", "sha256", sha[:12], "size", len(b))
	// Agents pick the new model up with the next Ready; reconnect them
	// when KWS is enabled so the swap happens right away.
	if s.Settings().KWSEnabled {
		s.kickKWSDevices("kws model updated")
	}
	writeJSON(w, http.StatusOK, map[string]any{"sha256": sha, "size": len(b)})
}
