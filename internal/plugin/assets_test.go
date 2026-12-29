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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yawaflua/marusya-gemini/pkg/pluginsdk"
)

func TestManifestWakeWordAndAssets(t *testing.T) {
	t.Run("agent wakeword only", func(t *testing.T) {
		m := Manifest{
			ID: "kws",
			Agent: &Side{
				WakeWord: &WakeWordSpec{Command: []string{"./run.sh"}},
			},
			Assets: []AssetSpec{{Name: "model.bin", MaxMB: 8, Optional: true}},
		}
		if err := m.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if !m.HasAgentSide() {
			t.Fatal("HasAgentSide = false, want true")
		}
		if m.Side(pluginsdk.HostAgent) != nil {
			t.Fatal("Side(agent) should be nil for wakeword-only plugin")
		}
		if !slices.Equal(m.Sides(), []string{pluginsdk.HostAgent}) {
			t.Fatalf("Sides = %v, want [agent]", m.Sides())
		}
	})

	t.Run("top-level wakeword", func(t *testing.T) {
		m := Manifest{
			ID:       "oww",
			WakeWord: &WakeWordSpec{Command: []string{"./oww"}},
		}
		if err := m.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if m.WakeWordSpec() == nil || !m.HasAgentSide() {
			t.Fatal("expected wakeword spec and agent side")
		}
	})

	t.Run("rejects invalid manifests", func(t *testing.T) {
		cases := []Manifest{
			{ID: "bad1", Server: &Side{Command: []string{"./s"}, WakeWord: &WakeWordSpec{Command: []string{"./w"}}}},
			{ID: "bad2", WakeWord: &WakeWordSpec{Command: []string{"./a"}}, Agent: &Side{WakeWord: &WakeWordSpec{Command: []string{"./b"}}}},
			{ID: "bad3", WakeWord: &WakeWordSpec{Command: []string{}}},
			{ID: "bad4", WakeWord: &WakeWordSpec{Command: []string{"./w"}}, Assets: []AssetSpec{{Name: "../escape.bin"}}},
			{ID: "bad5", WakeWord: &WakeWordSpec{Command: []string{"./w"}}, Assets: []AssetSpec{{Name: "plugin.json"}}},
			{ID: "bad6", WakeWord: &WakeWordSpec{Command: []string{"./w"}}, Assets: []AssetSpec{{Name: ".hidden"}}},
			{ID: "bad7", WakeWord: &WakeWordSpec{Command: []string{"./w"}}, Assets: []AssetSpec{{Name: "a.bin"}, {Name: "a.bin"}}},
		}
		for _, c := range cases {
			if err := c.Validate(); err == nil {
				t.Errorf("%s: expected validation error, got nil", c.ID)
			}
		}
	})
}

func TestAssetPersistenceAndConfig(t *testing.T) {
	dir := t.TempDir()
	specs := []AssetSpec{
		{Name: "model.bin", Label: "Model", MaxMB: 8, Optional: true},
		{Name: "models/sub.bin", MaxMB: 4},
	}

	got := InspectAssets(dir, specs)
	if len(got) != 2 || got[0].Present || got[1].Present {
		t.Fatalf("initial InspectAssets = %+v", got)
	}

	sha, err := WriteAssetFile(dir, "models/sub.bin", []byte("hello-model"))
	if err != nil {
		t.Fatalf("WriteAssetFile: %v", err)
	}
	got = InspectAssets(dir, specs)
	if !got[1].Present || got[1].SHA256 != sha || got[1].Size != 11 {
		t.Fatalf("after write InspectAssets[1] = %+v", got[1])
	}

	if err := RemoveAssetFile(dir, "models/sub.bin"); err != nil {
		t.Fatalf("RemoveAssetFile: %v", err)
	}
	got = InspectAssets(dir, specs)
	if got[1].Present {
		t.Fatalf("after remove Present = true")
	}

	def := json.RawMessage(`{"sp_threshold":0.2,"model":""}`)
	if err := WritePluginConfig(dir, json.RawMessage(`{"sp_threshold":0.35}`)); err != nil {
		t.Fatalf("WritePluginConfig: %v", err)
	}
	eff := ReadPluginConfig(dir, def)
	var m map[string]any
	if err := json.Unmarshal(eff, &m); err != nil {
		t.Fatalf("unmarshal effective config: %v", err)
	}
	if m["sp_threshold"] != 0.35 || m["model"] != "" {
		t.Fatalf("effective config = %v", m)
	}
}

func TestResolveWakeWordCommand(t *testing.T) {
	dir := t.TempDir()
	runPath := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(runPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ww := &WakeWordSpec{
		Command: []string{"./run.sh", "--rate", "{{rate}}"},
		Env: map[string]string{
			"KWS_SP":    "{{sp_threshold}}",
			"KWS_MODEL": "{{model}}",
		},
	}
	cfg := json.RawMessage(`{"rate":16000,"sp_threshold":0.25,"model":"custom.bin"}`)
	cmd, env := ResolveWakeWordCommand(dir, ww, cfg)
	if len(cmd) != 3 || cmd[0] != runPath || cmd[1] != "--rate" || cmd[2] != "16000" {
		t.Fatalf("cmd = %v, want [%s --rate 16000]", cmd, runPath)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"MARUSYA_PLUGIN_DIR=" + dir,
		"MARUSYA_PLUGIN_CONFIG=" + string(cfg),
		"KWS_SP=0.25",
		"KWS_MODEL=custom.bin",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("env missing %q:\n%s", want, joined)
		}
	}
}
