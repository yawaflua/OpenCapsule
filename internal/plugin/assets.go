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

package plugin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// SpeakerConfigFile stores the synced JSON configuration inside a speaker
// plugin's directory.
const SpeakerConfigFile = ".config.json"

var placeholderRe = regexp.MustCompile(`\{\{([a-zA-Z0-9_.-]+)\}\}`)

// AssetSpecByName looks up a declared asset by its relative path.
func AssetSpecByName(specs []AssetSpec, name string) (AssetSpec, bool) {
	for _, a := range specs {
		if a.Name == name {
			return a, true
		}
	}
	return AssetSpec{}, false
}

// InspectAssets checks which declared assets exist in dir and computes their
// sizes, timestamps and SHA-256 hashes for the web panel.
func InspectAssets(dir string, specs []AssetSpec) []AssetStatus {
	if len(specs) == 0 {
		return nil
	}
	out := make([]AssetStatus, 0, len(specs))
	for _, sp := range specs {
		st := AssetStatus{AssetSpec: sp}
		if dir != "" && ValidAssetName(sp.Name) {
			p := filepath.Join(dir, filepath.FromSlash(sp.Name))
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				st.Present = true
				st.Size = fi.Size()
				st.Modified = fi.ModTime().UTC().Format(time.RFC3339)
				if h, err := fileSHA256(p); err == nil {
					st.SHA256 = h
				}
			}
		}
		out = append(out, st)
	}
	return out
}

// WriteAssetFile atomically writes an uploaded asset into dir/name and
// returns its hex SHA-256 digest.
func WriteAssetFile(dir, name string, data []byte) (string, error) {
	if !ValidAssetName(name) {
		return "", fmt.Errorf("invalid asset name %q", name)
	}
	dest := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".asset-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// RemoveAssetFile deletes an uploaded asset from dir/name.
func RemoveAssetFile(dir, name string) error {
	if !ValidAssetName(name) {
		return fmt.Errorf("invalid asset name %q", name)
	}
	err := os.Remove(filepath.Join(dir, filepath.FromSlash(name)))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// ReadPluginConfig returns the synced config in dir/.config.json, falling back
// to def (or "{}") when absent or invalid.
func ReadPluginConfig(dir string, def json.RawMessage) json.RawMessage {
	if dir != "" {
		if b, err := os.ReadFile(filepath.Join(dir, SpeakerConfigFile)); err == nil {
			var obj map[string]any
			if json.Unmarshal(b, &obj) == nil && obj != nil {
				return mergeConfig(def, b)
			}
		}
	}
	return mergeConfig(def, nil)
}

// WritePluginConfig persists cfg into dir/.config.json atomically. Passing nil
// or empty removes the override file.
func WritePluginConfig(dir string, cfg json.RawMessage) error {
	path := filepath.Join(dir, SpeakerConfigFile)
	if len(cfg) == 0 || string(cfg) == "null" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(cfg, &obj); err != nil || obj == nil {
		return fmt.Errorf("plugin config must be a JSON object")
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// MergeConfig overlays override on top of def (both JSON objects) and returns
// a compact JSON object.
func MergeConfig(def, override json.RawMessage) json.RawMessage {
	return mergeConfig(def, override)
}

func mergeConfig(def, override json.RawMessage) json.RawMessage {
	out := map[string]any{}
	if len(def) > 0 {
		_ = json.Unmarshal(def, &out)
	}
	if len(override) > 0 {
		var over map[string]any
		if json.Unmarshal(override, &over) == nil {
			for k, v := range over {
				out[k] = v
			}
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

// ResolveWakeWordCommand prepares the argv and extra environment entries for
// running ww from plugin directory dir with effective JSON config cfg.
// Placeholders of the form {{key}} in command arguments and env values are
// replaced with stringified values from cfg (missing keys become empty).
func ResolveWakeWordCommand(dir string, ww *WakeWordSpec, cfg json.RawMessage) (cmd []string, env []string) {
	if ww == nil || len(ww.Command) == 0 {
		return nil, nil
	}
	vals := map[string]string{}
	if len(cfg) > 0 {
		var obj map[string]any
		if json.Unmarshal(cfg, &obj) == nil {
			for k, v := range obj {
				vals[k] = stringifyConfigValue(v)
			}
		}
	}
	interp := func(s string) string {
		return placeholderRe.ReplaceAllStringFunc(s, func(match string) string {
			sub := placeholderRe.FindStringSubmatch(match)
			if len(sub) < 2 {
				return ""
			}
			return vals[sub[1]]
		})
	}

	cmd = make([]string, len(ww.Command))
	for i, a := range ww.Command {
		cmd[i] = interp(a)
	}
	if dir != "" && cmd[0] != "" && !filepath.IsAbs(cmd[0]) {
		cand := filepath.Join(dir, cmd[0])
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			cmd[0] = cand
		}
	}

	cfgStr := "{}"
	if len(cfg) > 0 {
		cfgStr = string(cfg)
	}
	env = append(env, "MARUSYA_PLUGIN_DIR="+dir, "MARUSYA_PLUGIN_CONFIG="+cfgStr)
	keys := make([]string, 0, len(ww.Env))
	for k := range ww.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		env = append(env, k+"="+interp(ww.Env[k]))
	}
	return cmd, env
}

func stringifyConfigValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
