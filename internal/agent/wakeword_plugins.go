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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"github.com/yawaflua/marusya-gemini/internal/models"
	"github.com/yawaflua/marusya-gemini/internal/plugin"
	"github.com/yawaflua/marusya-gemini/internal/wakeword/exec"
)

// ReportLocalWake records the current local wake word detector state and
// forwards changes to the server via [models.TypeLocalWake] so the server
// can turn server-side idle audio streaming off or back on dynamically.
func (a *Agent) ReportLocalWake(active bool, source, errMsg string) {
	st := models.LocalWakeState{Active: active, Source: source, Error: errMsg}
	a.localWakeMu.Lock()
	changed := !a.localWakeSet || a.localWake != st
	a.localWake = st
	a.localWakeSet = true
	a.localWakeMu.Unlock()
	if !changed {
		return
	}
	conn := a.conn.Load()
	if conn == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
		defer cancel()
		_ = conn.Send(ctx, &models.Message{
			Type:      models.TypeLocalWake,
			LocalWake: &st,
		})
	}()
}

func (a *Agent) localWakeState() *models.LocalWakeState {
	a.localWakeMu.Lock()
	defer a.localWakeMu.Unlock()
	if !a.localWakeSet {
		return nil
	}
	cp := a.localWake
	return &cp
}

// wakeWordPlugin returns the active wake word plugin manifest in PluginsDir,
// if any. When more than one wakeword plugin is present on disk, the first
// alphabetically wins and a warning is logged.
func (a *Agent) wakeWordPlugin() (plugin.Manifest, bool) {
	if a.cfg.PluginsDir == "" {
		return plugin.Manifest{}, false
	}
	ms, _ := plugin.Discover(a.cfg.PluginsDir)
	var found []plugin.Manifest
	for _, m := range ms {
		if m.WakeWordSpec() != nil {
			found = append(found, m)
		}
	}
	if len(found) == 0 {
		return plugin.Manifest{}, false
	}
	if len(found) > 1 {
		ids := make([]string, len(found))
		for i, m := range found {
			ids[i] = m.ID
		}
		a.log.Warn("multiple wakeword plugins installed; using first alphabetically",
			"selected", found[0].ID, "all", strings.Join(ids, ","))
	}
	return found[0], true
}

// syncWakeWord applies the priority order for on-device wake word detection:
//  1. Static MARUSYA_WAKE_COMMAND (KWSSwitch == nil) — handled outside Switchable.
//  2. Installed wakeword plugin from PluginsDir.
//  3. Deprecated Ready.KWS server offer fallback.
func (a *Agent) syncWakeWord() {
	if a.cfg.KWSSwitch == nil {
		return
	}
	if m, ok := a.wakeWordPlugin(); ok {
		a.cancelKWSDownload()
		cfg := plugin.ReadPluginConfig(m.Dir, m.Config)
		cmd, env := plugin.ResolveWakeWordCommand(m.Dir, m.WakeWordSpec(), cfg)
		rev := wakeWordRevision(m, cfg)
		a.cfg.KWSSwitch.SetSpec(exec.Spec{
			Command: cmd,
			Dir:     m.Dir,
			Env:     env,
			Source:  "plugin:" + m.ID,
			Version: rev,
		})
		a.log.Info("wakeword plugin configured", "plugin", m.ID, "version", m.Version, "cmd", cmd[0])
		return
	}

	// No wakeword plugin installed: fall back to the latest deprecated Ready.KWS offer.
	a.kwsMu.Lock()
	offer := a.kwsOffer
	ctx := a.kwsCtx
	a.kwsMu.Unlock()
	if offer != nil && offer.Enabled && ctx != nil && ctx.Err() == nil {
		a.startKWSDownload(ctx, offer)
		return
	}
	a.cancelKWSDownload()
	a.cfg.KWSSwitch.SetSpec(exec.Spec{})
}

func wakeWordRevision(m plugin.Manifest, cfg []byte) string {
	h := sha256.New()
	h.Write([]byte(m.ID + "\x00" + m.Version + "\x00"))
	h.Write(cfg)
	for _, a := range plugin.InspectAssets(m.Dir, m.Assets) {
		h.Write([]byte("\x00" + a.Name + "=" + a.SHA256))
	}
	if mark, ok := plugin.ReadCatalogMark(m.Dir); ok {
		h.Write([]byte("\x00" + mark.SHA512))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// syncPluginAssets downloads/updates assets listed in p.Assets and removes
// previously declared assets that were deleted on the server.
func (a *Agent) syncPluginAssets(ctx context.Context, dir string, p models.CatalogPlugin) bool {
	changed := false
	want := map[string]models.CatalogAsset{}
	for _, asset := range p.Assets {
		if !plugin.ValidAssetName(asset.Name) || asset.SHA256 == "" {
			continue
		}
		want[asset.Name] = asset
		dest := filepath.Join(dir, filepath.FromSlash(asset.Name))
		u, err := serverURL(a.cfg.ServerURL, asset.Path)
		if err != nil {
			a.log.Warn("catalog plugin asset: bad path", "plugin", p.ID, "asset", asset.Name, "err", err)
			continue
		}
		prevSHA := ""
		for _, st := range plugin.InspectAssets(dir, []plugin.AssetSpec{{Name: asset.Name}}) {
			if st.Present {
				prevSHA = st.SHA256
			}
		}
		if prevSHA == asset.SHA256 {
			continue
		}
		if err := ensureParentDir(dest); err != nil {
			a.log.Warn("catalog plugin asset: mkdir", "plugin", p.ID, "asset", asset.Name, "err", err)
			continue
		}
		maxBytes := int64(plugin.MaxAssetMaxMB) << 20
		if _, err := fetchKWSFile(ctx, u, dest, a.cfg.Token, asset.SHA256, maxBytes, 0o644); err != nil {
			a.log.Warn("catalog plugin asset: download failed", "plugin", p.ID, "asset", asset.Name, "err", err)
			continue
		}
		a.log.Info("catalog plugin asset synced", "plugin", p.ID, "asset", asset.Name)
		changed = true
	}

	if man, err := plugin.Load(dir); err == nil {
		for _, spec := range man.Assets {
			if _, keep := want[spec.Name]; keep {
				continue
			}
			for _, st := range plugin.InspectAssets(dir, []plugin.AssetSpec{spec}) {
				if st.Present {
					if err := plugin.RemoveAssetFile(dir, spec.Name); err == nil {
						a.log.Info("catalog plugin asset removed", "plugin", p.ID, "asset", spec.Name)
						changed = true
					}
				}
			}
		}
	}
	return changed
}

func ensureParentDir(dest string) error {
	return os.MkdirAll(filepath.Dir(dest), 0o755)
}
