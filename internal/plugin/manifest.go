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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/yawaflua/marusya-gemini/pkg/pluginsdk"
)

// ManifestFile is the name of the manifest in a plugin directory.
const ManifestFile = "plugin.json"

// Manifest describes a plugin:
//
//	{
//	  "id": "weather-station",
//	  "name": "Метеостанция",
//	  "version": "1.0.0",
//	  "description": "...",
//	  "server": {"command": ["./weather-station"]},
//	  "agent":  {"command": ["python3", "agent.py"], "env": {"X": "1"}},
//	  "config": {"city": "London"}
//	}
//
// A plugin runs on the server, on the speaker or on both, depending on which
// of "server", "agent" and "wakeword" are present.
type Manifest struct {
	ID          string          `json:"id"`
	Name        string          `json:"name,omitempty"`
	Version     string          `json:"version,omitempty"`
	Description string          `json:"description,omitempty"`
	Server      *Side           `json:"server,omitempty"`
	Agent       *Side           `json:"agent,omitempty"`
	WakeWord    *WakeWordSpec   `json:"wakeword,omitempty"`
	Assets      []AssetSpec     `json:"assets,omitempty"`
	Config      json.RawMessage `json:"config,omitempty"`

	// Dir is the directory of the plugin.
	Dir string `json:"-"`
}

// Side is how to start a plugin on one host.
type Side struct {
	// Command is the program and its arguments. A program found in the
	// plugin directory is started from there, otherwise from PATH.
	Command []string `json:"command,omitempty"`
	// Env adds environment variables.
	Env map[string]string `json:"env,omitempty"`
	// WakeWord, allowed inside "agent", declares an on-device wake word
	// spotter process (same as top-level "wakeword"). Putting it inside
	// "agent" also marks the plugin as agent-side for older registries.
	WakeWord *WakeWordSpec `json:"wakeword,omitempty"`
}

// WakeWordSpec describes an on-device keyword spotter process launched by
// the agent via internal/wakeword/exec. It receives 16 kHz LINEAR16 mono PCM
// on stdin and prints detection lines (plain text or JSON
// {"event":"detection",...}) to stdout.
type WakeWordSpec struct {
	Command []string          `json:"command"`
	Env     map[string]string `json:"env,omitempty"`
}

// AssetSpec declares a user-supplied file (such as a wake word or speech
// model) uploaded through the web panel and placed in the plugin directory.
type AssetSpec struct {
	Name        string `json:"name"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`
	MaxMB       int    `json:"max_mb,omitempty"`
	Optional    bool   `json:"optional,omitempty"`
}

// AssetStatus is an [AssetSpec] enriched with on-disk presence and metadata
// for the web panel.
type AssetStatus struct {
	AssetSpec
	Present  bool   `json:"present"`
	Size     int64  `json:"size,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	Modified string `json:"modified,omitempty"`
}

// DefaultAssetMaxMB and MaxAssetMaxMB bound uploaded plugin asset sizes.
const (
	DefaultAssetMaxMB = 64
	MaxAssetMaxMB     = 512
)

// MaxBytes returns the maximum allowed upload size for the asset in bytes.
func (a AssetSpec) MaxBytes() int64 {
	mb := a.MaxMB
	if mb <= 0 {
		mb = DefaultAssetMaxMB
	}
	if mb > MaxAssetMaxMB {
		mb = MaxAssetMaxMB
	}
	return int64(mb) << 20
}

// WakeWordSpec returns the on-device wake word specification from either
// top-level "wakeword" or "agent.wakeword", or nil if the plugin is not a
// wake word spotter.
func (m Manifest) WakeWordSpec() *WakeWordSpec {
	if m.WakeWord != nil {
		return m.WakeWord
	}
	if m.Agent != nil {
		return m.Agent.WakeWord
	}
	return nil
}

// HasAgentSide reports whether the plugin runs on the speaker (either as a
// JSON-RPC agent plugin, an on-device wake word spotter, or both).
func (m Manifest) HasAgentSide() bool {
	return (m.Agent != nil && len(m.Agent.Command) > 0) || m.WakeWordSpec() != nil
}

// Side returns the JSON-RPC side for host, or nil.
func (m Manifest) Side(host string) *Side {
	if host == pluginsdk.HostAgent {
		if m.Agent != nil && len(m.Agent.Command) > 0 {
			return m.Agent
		}
		return nil
	}
	return m.Server
}

// Sides lists the hosts the plugin runs on.
func (m Manifest) Sides() []string {
	var out []string
	if m.Server != nil {
		out = append(out, pluginsdk.HostServer)
	}
	if m.HasAgentSide() {
		out = append(out, pluginsdk.HostAgent)
	}
	return out
}

var (
	idRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
	toolRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)
)

// ValidAssetName reports whether name is a safe relative path inside a plugin
// directory that does not overwrite manifest or internal metadata files.
func ValidAssetName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(name))
	if clean != name || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return false
	}
	if clean == ManifestFile {
		return false
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

// Validate checks the manifest.
func (m Manifest) Validate() error {
	if !idRe.MatchString(m.ID) {
		return fmt.Errorf("plugin id %q: use lowercase letters, digits, '.', '_' and '-'", m.ID)
	}
	if m.Server == nil && m.Agent == nil && m.WakeWord == nil {
		return fmt.Errorf("plugin %s: neither \"server\", \"agent\" nor \"wakeword\" is set", m.ID)
	}
	if m.Server != nil {
		if m.Server.WakeWord != nil {
			return fmt.Errorf("plugin %s: wakeword is only supported on the agent side", m.ID)
		}
		if len(m.Server.Command) == 0 || m.Server.Command[0] == "" {
			return fmt.Errorf("plugin %s: empty server command", m.ID)
		}
	}
	if m.WakeWord != nil && m.Agent != nil && m.Agent.WakeWord != nil {
		return fmt.Errorf("plugin %s: duplicate wakeword specification", m.ID)
	}
	if m.Agent != nil {
		hasCmd := len(m.Agent.Command) > 0 && m.Agent.Command[0] != ""
		if !hasCmd && m.Agent.WakeWord == nil {
			return fmt.Errorf("plugin %s: empty agent command", m.ID)
		}
	}
	if ww := m.WakeWordSpec(); ww != nil {
		if len(ww.Command) == 0 || ww.Command[0] == "" {
			return fmt.Errorf("plugin %s: empty wakeword command", m.ID)
		}
	}
	seenAssets := map[string]bool{}
	for _, a := range m.Assets {
		if !ValidAssetName(a.Name) {
			return fmt.Errorf("plugin %s: invalid asset name %q", m.ID, a.Name)
		}
		if seenAssets[a.Name] {
			return fmt.Errorf("plugin %s: duplicate asset %q", m.ID, a.Name)
		}
		seenAssets[a.Name] = true
		if a.MaxMB < 0 || a.MaxMB > MaxAssetMaxMB {
			return fmt.Errorf("plugin %s: asset %q max_mb must be 0..%d", m.ID, a.Name, MaxAssetMaxMB)
		}
	}
	if len(m.Config) > 0 {
		var obj map[string]any
		if err := json.Unmarshal(m.Config, &obj); err != nil {
			return fmt.Errorf("plugin %s: config must be a JSON object", m.ID)
		}
	}
	return nil
}

// Load reads the manifest in dir.
func Load(dir string) (Manifest, error) {
	var m Manifest
	b, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%s: %w", filepath.Join(dir, ManifestFile), err)
	}
	m.Dir, _ = filepath.Abs(dir)
	return m, m.Validate()
}

// Discover loads the manifests in the subdirectories of root, sorted by id.
// Broken manifests are returned as errors and skipped.
func Discover(root string) ([]Manifest, []error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []error{err}
	}
	var (
		out  []Manifest
		errs []error
		seen = map[string]string{}
	)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue // follows symlinks to directories
		}
		if _, err := os.Stat(filepath.Join(dir, ManifestFile)); err != nil {
			continue
		}
		m, err := Load(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if other, ok := seen[m.ID]; ok {
			errs = append(errs, fmt.Errorf("plugin %s in %s: already loaded from %s", m.ID, dir, other))
			continue
		}
		seen[m.ID] = dir
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b Manifest) int { return strings.Compare(a.ID, b.ID) })
	return out, errs
}

// ValidTool checks a tool declared by a plugin.
func ValidTool(t pluginsdk.ToolSpec) error {
	if !toolRe.MatchString(t.Name) {
		return fmt.Errorf("tool name %q: use ^[a-z][a-z0-9_]{0,47}$", t.Name)
	}
	if strings.TrimSpace(t.Description) == "" {
		return fmt.Errorf("tool %s: empty description", t.Name)
	}
	for _, p := range t.Params {
		switch p.Type {
		case pluginsdk.TypeString, pluginsdk.TypeInteger, pluginsdk.TypeNumber, pluginsdk.TypeBoolean:
		default:
			return fmt.Errorf("tool %s: parameter %q has type %q", t.Name, p.Name, p.Type)
		}
		if p.Name == "" {
			return fmt.Errorf("tool %s: unnamed parameter", t.Name)
		}
	}
	return nil
}
