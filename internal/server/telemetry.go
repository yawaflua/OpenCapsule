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
	"context"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/yawaflua/marusya-gemini/internal/plugin"
	"github.com/yawaflua/marusya-gemini/internal/provider/registry"
	"github.com/yawaflua/marusya-gemini/internal/telemetry"
)

func (s *Server) telemetryIDPath() string {
	if s.cfg.TelemetryIDFile != "" {
		return s.cfg.TelemetryIDFile
	}
	if s.cfg.SettingsFile != "" {
		return filepath.Join(filepath.Dir(s.cfg.SettingsFile), "telemetry-id")
	}
	return ""
}

// StartTelemetry launches the background anonymous telemetry reporter when
// Config.TelemetryURL is configured. It checks Settings.TelemetryEnabled before
// every send, so toggling telemetry off in the web panel takes effect at once.
func (s *Server) StartTelemetry(ctx context.Context) {
	if s.cfg.TelemetryURL == "" {
		return
	}
	rep := &telemetry.Reporter{
		URL:     s.cfg.TelemetryURL,
		Client:  s.cfg.HTTPClient,
		Enabled: func() bool { return s.Settings().TelemetryEnabled },
		Build:   s.TelemetryReport,
		Logger:  s.cfg.Logger,
	}
	go rep.Run(ctx)
}

// TelemetryReport builds the exact anonymous payload sent by product telemetry
// (and shown in the web panel preview). It intentionally excludes errors,
// device IDs, IPs, locations, prompts, transcripts, API keys and non-catalog
// plugin names.
func (s *Server) TelemetryReport() telemetry.Report {
	catalogSet := s.serverCatalogPlugins()
	catalogList := make([]string, 0, len(catalogSet))
	for id := range catalogSet {
		catalogList = append(catalogList, id)
	}
	slices.Sort(catalogList)

	provKind, sttKind, ttsKind := s.activeProviderKinds(catalogSet)

	kwsMode := "none"
	switch {
	case s.kwsReady():
		kwsMode = "on_device"
	case s.cfg.WakeURL != "" && s.Settings().WakeWords != "":
		kwsMode = "server"
	}

	var speakers []telemetry.SpeakerReport
	for _, d := range s.sessions() {
		sr := telemetry.SpeakerReport{
			AgentVersion: d.hello.AgentVersion,
		}
		if hw := d.hello.Hardware; hw != nil {
			sr.HardwareModel = hw.Model
			sr.Board = hw.Board
			sr.SoC = hw.SoC
			sr.Arch = hw.Arch
			sr.Kernel = hw.Kernel
		}
		if sr.HardwareModel == "" {
			sr.HardwareModel = "unknown"
		}
		if s.cfg.PluginsDir != "" {
			var spIDs []string
			for _, cp := range s.catalogPluginsFor(d.hello.DeviceID) {
				spIDs = append(spIDs, cp.ID)
			}
			slices.Sort(spIDs)
			sr.CatalogPlugins = spIDs
		}
		speakers = append(speakers, sr)
	}

	return telemetry.Report{
		InstallID:      s.telemetryID,
		ServerVersion:  s.cfg.Version,
		ServerOS:       runtime.GOOS,
		ServerArch:     runtime.GOARCH,
		ProviderKind:   provKind,
		STTKind:        sttKind,
		TTSKind:        ttsKind,
		KWSMode:        kwsMode,
		CatalogPlugins: catalogList,
		Speakers:       speakers,
	}
}

func (s *Server) serverCatalogPlugins() map[string]bool {
	out := map[string]bool{}
	if s.plugins == nil || s.cfg.PluginsDir == "" {
		return out
	}
	for _, st := range s.plugins.List() {
		if _, ok := plugin.ReadCatalogMark(filepath.Join(s.cfg.PluginsDir, st.ID)); ok {
			out[st.ID] = true
		}
	}
	return out
}

func (s *Server) activeProviderKinds(catalogPlugins map[string]bool) (provKind, sttKind, ttsKind string) {
	if s.cfg.Providers != nil {
		views, active := s.cfg.Providers.List()
		if active != registry.DefaultID {
			for _, v := range views {
				if v.ID != active {
					continue
				}
				provKind = string(v.Kind)
				if v.Kind == registry.KindGemini || v.Kind == registry.KindOpenAIRealtime {
					return provKind, "native", "native"
				}
				if v.STTProvider != "" || v.TTSProvider != "" {
					return provKind,
						classifySpeechRef(v.STTProvider, views, catalogPlugins),
						classifySpeechRef(v.TTSProvider, views, catalogPlugins)
				}
				sp := classifySpeechRef(v.Speech, views, catalogPlugins)
				return provKind, sp, sp
			}
		}
	}
	name := ""
	if s.cfg.Provider != nil {
		name = s.cfg.Provider.Name()
	}
	switch {
	case strings.HasPrefix(name, "gemini"):
		return "gemini", "native", "native"
	case strings.HasPrefix(name, "openai-realtime"):
		return "openai-realtime", "native", "native"
	case strings.HasPrefix(name, "openai"):
		return "openai", "openai", "openai"
	case strings.HasPrefix(name, "claude"):
		return "anthropic", "gemini", "gemini"
	case strings.HasPrefix(name, "plugin:"):
		return "plugin", "gemini", "gemini"
	case name != "":
		return name, "", ""
	default:
		return "unknown", "", ""
	}
}

func classifySpeechRef(ref string, views []registry.View, catalogPlugins map[string]bool) string {
	switch {
	case ref == "":
		return "gemini"
	case ref == registry.SpeechSelf:
		return "openai"
	case strings.HasPrefix(ref, registry.SpeechPlugin):
		rest := strings.TrimPrefix(ref, registry.SpeechPlugin)
		plugID, _, _ := strings.Cut(rest, "/")
		if catalogPlugins[plugID] {
			return "plugin:" + plugID
		}
		return "plugin:custom"
	default:
		for _, v := range views {
			if v.ID == ref {
				return string(v.Kind)
			}
		}
		return "other"
	}
}

// handleTelemetryPreview serves GET /panel/api/telemetry/preview so the user
// can inspect the exact anonymous JSON before or after enabling telemetry.
func (s *Server) handleTelemetryPreview(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": s.Settings().TelemetryEnabled,
		"url":     s.cfg.TelemetryURL,
		"report":  s.TelemetryReport(),
	})
}
