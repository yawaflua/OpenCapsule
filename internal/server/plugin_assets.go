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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"

	"github.com/yawaflua/marusya-gemini/internal/plugin"
)

// Plugin asset upload/delete and speaker plugin config API. Both server-side
// plugins and speaker-side catalog plugins share these endpoints: uploading
// an asset writes it into the server plugin directory (restarting the server
// plugin) and/or the speaker plugin asset cache (pushing an updated
// TypeCatalogPlugins list so assigned speakers sync the file).

func (s *Server) setSpeakerPluginConfig(id string, cfg json.RawMessage) (bool, error) {
	if s.cfg.PluginsDir == "" || !pluginIDRe.MatchString(id) {
		return false, nil
	}
	reset := len(cfg) == 0 || string(cfg) == "null"
	if !reset {
		var obj map[string]any
		if err := json.Unmarshal(cfg, &obj); err != nil || obj == nil {
			return false, errors.New("настройки плагина должны быть JSON-объектом")
		}
	}
	s.catmu.Lock()
	sp, ok := s.readSpeakerPlugin(id)
	if !ok {
		s.catmu.Unlock()
		return false, nil
	}
	if reset {
		sp.Config = nil
	} else {
		sp.Config = cfg
	}
	err := s.writeSpeakerPlugin(id, sp)
	devices := append([]string(nil), sp.Devices...)
	s.catmu.Unlock()
	if err != nil {
		return true, err
	}
	s.pushCatalogPluginsTo(devices...)
	s.events.publish(Event{Kind: EventPlugins})
	return true, nil
}

func (s *Server) handlePluginAssetUpload(w http.ResponseWriter, r *http.Request) {
	if s.cfg.PluginsDir == "" {
		writeError(w, http.StatusConflict, errNoPlugins)
		return
	}
	id := r.PathValue("id")
	name := r.PathValue("name")
	if !pluginIDRe.MatchString(id) || !plugin.ValidAssetName(name) {
		writeError(w, http.StatusBadRequest, errors.New("недопустимое имя плагина или файла"))
		return
	}

	var (
		srvMan    plugin.Manifest
		srvHas    bool
		srvSpec   plugin.AssetSpec
		spkHas    bool
		spkSpec   plugin.AssetSpec
		specFound bool
		maxBytes  int64
	)
	if s.plugins != nil {
		if m, ok := s.plugins.Manifest(id); ok {
			if a, ok := plugin.AssetSpecByName(m.Assets, name); ok {
				srvMan, srvHas, srvSpec = m, true, a
				specFound, maxBytes = true, a.MaxBytes()
			}
		}
	}
	s.catmu.Lock()
	if sp, ok := s.readSpeakerPlugin(id); ok {
		if a, ok := plugin.AssetSpecByName(sp.AssetSpecs, name); ok {
			spkHas, spkSpec = true, a
			if !specFound || a.MaxBytes() < maxBytes {
				maxBytes = a.MaxBytes()
			}
			specFound = true
		}
	}
	s.catmu.Unlock()
	if !specFound {
		writeError(w, http.StatusNotFound, errors.New("плагин не объявляет такой файл"))
		return
	}
	_ = srvSpec
	_ = spkSpec

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+(1<<20))
	f, _, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("нужен файл в поле file: %w", err))
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("не удалось прочитать файл: %w", err))
		return
	}
	if int64(len(data)) > maxBytes {
		writeError(w, http.StatusBadRequest, fmt.Errorf("файл больше %d МБ", maxBytes>>20))
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("файл пустой"))
		return
	}

	if srvHas {
		if _, err := plugin.WriteAssetFile(srvMan.Dir, name, data); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("не удалось сохранить файл: %w", err))
			return
		}
		_ = s.plugins.Restart(id)
	}
	if spkHas {
		s.catmu.Lock()
		sp, ok := s.readSpeakerPlugin(id)
		var devices []string
		if ok {
			devices = append([]string(nil), sp.Devices...)
		}
		assetDir := s.speakerAssetDir(id)
		_, err = plugin.WriteAssetFile(assetDir, name, data)
		s.catmu.Unlock()
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("не удалось сохранить файл для колонки: %w", err))
			return
		}
		s.kwsHashes.invalidate(filepath.Join(assetDir, filepath.FromSlash(name)))
		s.pushCatalogPluginsTo(devices...)
	}
	s.cfg.Logger.Info("plugin asset uploaded", "plugin", id, "asset", name, "size", len(data))
	s.events.publish(Event{Kind: EventPlugins})
	writeJSON(w, http.StatusOK, s.pluginsState())
}

func (s *Server) handlePluginAssetDelete(w http.ResponseWriter, r *http.Request) {
	if s.cfg.PluginsDir == "" {
		writeError(w, http.StatusConflict, errNoPlugins)
		return
	}
	id := r.PathValue("id")
	name := r.PathValue("name")
	if !pluginIDRe.MatchString(id) || !plugin.ValidAssetName(name) {
		writeError(w, http.StatusBadRequest, errors.New("недопустимое имя плагина или файла"))
		return
	}

	found := false
	if s.plugins != nil {
		if m, ok := s.plugins.Manifest(id); ok {
			if _, ok := plugin.AssetSpecByName(m.Assets, name); ok {
				found = true
				if err := plugin.RemoveAssetFile(m.Dir, name); err != nil {
					writeError(w, http.StatusInternalServerError, err)
					return
				}
				_ = s.plugins.Restart(id)
			}
		}
	}
	s.catmu.Lock()
	var devices []string
	var spkErr error
	if sp, ok := s.readSpeakerPlugin(id); ok {
		if _, ok := plugin.AssetSpecByName(sp.AssetSpecs, name); ok {
			found = true
			assetDir := s.speakerAssetDir(id)
			spkErr = plugin.RemoveAssetFile(assetDir, name)
			s.kwsHashes.invalidate(filepath.Join(assetDir, filepath.FromSlash(name)))
			devices = append([]string(nil), sp.Devices...)
		}
	}
	s.catmu.Unlock()
	if spkErr != nil {
		writeError(w, http.StatusInternalServerError, spkErr)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, errors.New("плагин не объявляет такой файл"))
		return
	}
	if len(devices) > 0 {
		s.pushCatalogPluginsTo(devices...)
	}
	s.cfg.Logger.Info("plugin asset deleted", "plugin", id, "asset", name)
	s.events.publish(Event{Kind: EventPlugins})
	writeJSON(w, http.StatusOK, s.pluginsState())
}
