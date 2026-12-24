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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/pkg/pluginsdk"
	"github.com/yawaflua/marusya-gemini/pkg/pluginsdk/jsonrpc"
)

func TestExtractTicket(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"nkm1abcdefgh234567", "nkm1abcdefgh234567", true},
		{"  nikgobd pair nkm1abcdefgh234567  ", "nkm1abcdefgh234567", true},
		{`sh /tmp/nikgobd-install.sh "nkm1abcdefgh234567"`, "nkm1abcdefgh234567", true},
		{"baretoken", "baretoken", true},
		{"", "", false},
		{"   ", "", false},
		{"--flag", "", false},
		{"nikgobd pair", "", false},
	}
	for _, tc := range cases {
		got, err := ExtractTicket(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("ExtractTicket(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Errorf("ExtractTicket(%q) = %q, nil; want error", tc.in, got)
		}
	}
}

func TestResolveDataDir(t *testing.T) {
	home := t.TempDir()
	tomlPath := filepath.Join(home, ".config", "nikgob", "nikgobd.toml")
	if err := os.MkdirAll(filepath.Dir(tomlPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tomlPath, []byte("# comment\ndata_dir = \"~/custom-nikgob\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home}
	getenv := func(k string) string { return env[k] }

	if got := ResolveDataDir(Config{DataDir: "~/explicit"}, getenv); got != filepath.Join(home, "explicit") {
		t.Errorf("explicit DataDir = %q", got)
	}
	if got := ResolveDataDir(Config{}, getenv); got != filepath.Join(home, "custom-nikgob") {
		t.Errorf("from nikgobd.toml = %q", got)
	}
	env["NIKGOBD_DATA_DIR"] = "/srv/nikgobd"
	if got := ResolveDataDir(Config{}, getenv); got != "/srv/nikgobd" {
		t.Errorf("from env = %q", got)
	}
	delete(env, "NIKGOBD_DATA_DIR")
	os.Remove(tomlPath)
	if got := ResolveDataDir(Config{}, getenv); got != filepath.Join(home, ".local", "share", "nikgobd") {
		t.Errorf("default XDG = %q", got)
	}
}

func TestReadStatus(t *testing.T) {
	dir := t.TempDir()
	meshDir := filepath.Join(dir, "mesh")
	if err := os.MkdirAll(meshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(meshDir, "pair-code"), []byte("042917\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate running nikgobd holding nikgobd.lock.
	lockPath := filepath.Join(dir, "nikgobd.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lf.Close()
		t.Fatal(err)
	}

	st := ReadStatus(dir)
	if !st.Running || st.Paired || st.PairCode != "042917" {
		t.Fatalf("unpaired status = %+v", st)
	}

	lf.Close()
	st = ReadStatus(dir)
	if st.Running {
		t.Fatalf("expected Running=false after closing lock: %+v", st)
	}

	// Write ring.json with one active and one revoked member.
	ringJSON := `{
		"v": 1,
		"ring": "ringpub123",
		"me": {"node": "node-pi", "name": "Кухня", "kind": "pi", "scope": "owner", "issued_ms": 200},
		"members": [
			{"node": "node-pi", "name": "Кухня", "kind": "pi", "scope": "owner", "issued_ms": 200},
			{"node": "node-pc", "name": "ПК", "kind": "pc", "scope": "owner", "issued_ms": 100},
			{"node": "node-old", "name": "Старый", "kind": "phone", "scope": "guest", "issued_ms": 50}
		],
		"revoked": [
			{"node": "node-old", "revoked_ms": 60}
		]
	}`
	if err := os.WriteFile(filepath.Join(meshDir, "ring.json"), []byte(ringJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	st = ReadStatus(dir)
	if !st.Paired || st.PairCode != "" || st.Name != "Кухня" || st.Scope != "owner" || len(st.Members) != 2 {
		t.Fatalf("paired status = %+v", st)
	}
}

type fakeRunner struct {
	mu   sync.Mutex
	bin  string
	args []string
	fn   func(bin string, args []string) (string, error)
}

func (r *fakeRunner) Run(_ context.Context, bin string, args ...string) (string, error) {
	r.mu.Lock()
	r.bin = bin
	r.args = append([]string(nil), args...)
	fn := r.fn
	r.mu.Unlock()
	return fn(bin, args)
}

func TestPairAndTokenCLI(t *testing.T) {
	r := &fakeRunner{fn: func(_ string, args []string) (string, error) {
		if args[0] == "pair" {
			return "paired with PC", nil
		}
		return "nk_secret_token_123\n", nil
	}}
	cfg := Config{Nikgobd: "/usr/local/bin/nikgobd", ConfigFile: "/etc/nikgobd.toml"}

	msg, err := PairWithTicket(context.Background(), r, cfg, "nikgobd pair nkm1abcdefgh234567")
	if err != nil || msg != "paired with PC" {
		t.Fatalf("PairWithTicket = %q, %v", msg, err)
	}
	wantPair := []string{"pair", "nkm1abcdefgh234567", "--config", "/etc/nikgobd.toml"}
	if r.bin != "/usr/local/bin/nikgobd" || !reflect.DeepEqual(r.args, wantPair) {
		t.Fatalf("pair invocation = %s %v; want %v", r.bin, r.args, wantPair)
	}

	tok, err := CreateAPIToken(context.Background(), r, cfg, "Маруся", "control", "assistant")
	if err != nil || tok != "nk_secret_token_123" {
		t.Fatalf("CreateAPIToken = %q, %v", tok, err)
	}
	wantTok := []string{"token", "Маруся", "control", "assistant", "--config", "/etc/nikgobd.toml"}
	if !reflect.DeepEqual(r.args, wantTok) {
		t.Fatalf("token invocation = %v; want %v", r.args, wantTok)
	}

	if _, err := CreateAPIToken(context.Background(), r, cfg, "Маруся", "bogus", "assistant"); err == nil {
		t.Error("expected error for invalid preset")
	}
}

// TestServerAndSpeakerEndToEnd wires both plugin halves in memory over JSON-RPC
// pipes and verifies status push, LLM tools, and panel HTTP endpoints.
func TestServerAndSpeakerEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dataDir := t.TempDir()
	meshDir := filepath.Join(dataDir, "mesh")
	if err := os.MkdirAll(meshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(meshDir, "pair-code"), []byte("135790\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{fn: func(_ string, args []string) (string, error) {
		switch args[0] {
		case "pair":
			_ = os.Remove(filepath.Join(meshDir, "pair-code"))
			_ = os.WriteFile(filepath.Join(meshDir, "ring.json"), []byte(`{
				"v":1,"ring":"r1",
				"me":{"node":"n1","name":"Кухня","kind":"pi","scope":"owner","issued_ms":10},
				"members":[{"node":"n1","name":"Кухня","kind":"pi","scope":"owner","issued_ms":10}]
			}`), 0o600)
			return "paired with Desktop", nil
		case "token":
			return "nk_live_test_token", nil
		default:
			return "", errors.New("unexpected")
		}
	}}

	srvPlugin := pluginsdk.New()
	setupServer(ctx, srvPlugin)
	agtPlugin := pluginsdk.New()
	setupSpeaker(ctx, agtPlugin, runner)

	var srvConn, agtConn *jsonrpc.Conn
	startHalf := func(p *pluginsdk.Plugin, onHostCall func(method string, params json.RawMessage) (any, error)) *jsonrpc.Conn {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		go func() { _ = p.Serve(ctx, inR, outW) }()
		conn := jsonrpc.New(outR, inW, func(_ context.Context, method string, params json.RawMessage) (any, error) {
			return onHostCall(method, params)
		})
		go func() { _ = conn.Run(ctx) }()
		t.Cleanup(func() {
			inW.Close()
			outR.Close()
		})
		return conn
	}

	srvConn = startHalf(srvPlugin, func(method string, params json.RawMessage) (any, error) {
		switch method {
		case pluginsdk.MethodDevices:
			return pluginsdk.DevicesResult{Devices: []pluginsdk.Device{{ID: "kitchen"}}}, nil
		case pluginsdk.MethodSend:
			var sp pluginsdk.SendParams
			_ = json.Unmarshal(params, &sp)
			if agtConn != nil {
				agtConn.Notify(pluginsdk.MethodMessage, pluginsdk.Message{Device: "kitchen", Data: sp.Data})
			}
			return nil, nil
		default:
			return nil, nil
		}
	})

	agtConn = startHalf(agtPlugin, func(method string, params json.RawMessage) (any, error) {
		switch method {
		case pluginsdk.MethodSend:
			var sp pluginsdk.SendParams
			_ = json.Unmarshal(params, &sp)
			if srvConn != nil {
				srvConn.Notify(pluginsdk.MethodMessage, pluginsdk.Message{Device: "kitchen", Data: sp.Data})
			}
			return nil, nil
		case pluginsdk.MethodCommand:
			return map[string]any{}, nil
		default:
			return nil, nil
		}
	})

	var srvInit pluginsdk.InitializeResult
	if err := srvConn.Call(ctx, pluginsdk.MethodInitialize, pluginsdk.InitializeParams{
		Protocol: pluginsdk.ProtocolVersion,
		Host:     pluginsdk.HostServer,
	}, &srvInit); err != nil {
		t.Fatalf("server init: %v", err)
	}
	if srvInit.HTTP == nil || srvInit.HTTP.Public {
		t.Fatalf("expected private HTTP spec, got %+v", srvInit.HTTP)
	}

	cfgBytes, _ := json.Marshal(Config{DataDir: dataDir, PollSeconds: 60})
	var agtInit pluginsdk.InitializeResult
	if err := agtConn.Call(ctx, pluginsdk.MethodInitialize, pluginsdk.InitializeParams{
		Protocol: pluginsdk.ProtocolVersion,
		Host:     pluginsdk.HostAgent,
		Config:   cfgBytes,
		Device:   &pluginsdk.Device{ID: "kitchen"},
	}, &agtInit); err != nil {
		t.Fatalf("agent init: %v", err)
	}

	// 1. Check nikgob_status tool returns the 6-digit pairing code.
	var statusOut map[string]any
	if err := srvConn.Call(ctx, pluginsdk.MethodToolCall, pluginsdk.ToolCallParams{
		Name:   "nikgob_status",
		Device: pluginsdk.Device{ID: "kitchen"},
	}, &statusOut); err != nil {
		t.Fatalf("nikgob_status: %v", err)
	}
	speakers := statusOut["speakers"].(map[string]any)
	kitchen := speakers["kitchen"].(map[string]any)
	if kitchen["pair_code"] != "135790" || kitchen["paired"] != false {
		t.Fatalf("unexpected initial status: %+v", kitchen)
	}

	// 2. Pair via HTTP POST /pair.
	var pairHTTP pluginsdk.HTTPResponse
	if err := srvConn.Call(ctx, pluginsdk.MethodHTTP, pluginsdk.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/pair",
		Body:   []byte(`{"device":"kitchen","ticket":"nikgobd pair nkm1abcdefgh234567"}`),
	}, &pairHTTP); err != nil {
		t.Fatalf("HTTP /pair: %v", err)
	}
	if pairHTTP.Status != http.StatusOK || !strings.Contains(string(pairHTTP.Body), `"paired":true`) {
		t.Fatalf("HTTP /pair = %d %s", pairHTTP.Status, pairHTTP.Body)
	}

	// 3. Issue an API token via HTTP POST /token.
	var tokHTTP pluginsdk.HTTPResponse
	if err := srvConn.Call(ctx, pluginsdk.MethodHTTP, pluginsdk.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/token",
		Body:   []byte(`{"device":"kitchen","name":"Маруся","preset":"control","actor":"assistant"}`),
	}, &tokHTTP); err != nil {
		t.Fatalf("HTTP /token: %v", err)
	}
	if tokHTTP.Status != http.StatusOK || !strings.Contains(string(tokHTTP.Body), `"nk_live_test_token"`) {
		t.Fatalf("HTTP /token = %d %s", tokHTTP.Status, tokHTTP.Body)
	}

	// 4. Verify HTML panel page renders.
	var pageHTTP pluginsdk.HTTPResponse
	if err := srvConn.Call(ctx, pluginsdk.MethodHTTP, pluginsdk.HTTPRequest{
		Method: http.MethodGet,
		Path:   "/",
	}, &pageHTTP); err != nil {
		t.Fatalf("HTTP /: %v", err)
	}
	if pageHTTP.Status != http.StatusOK || !strings.Contains(string(pageHTTP.Body), "Авторизация music.nikgob") {
		t.Fatalf("HTTP / = %d", pageHTTP.Status)
	}

	// 5. Verify embedded declarative admin panel page (page.render + page.action).
	var uiPage pluginsdk.PageRenderResult
	if err := srvConn.Call(ctx, pluginsdk.MethodPageRender, pluginsdk.PageRenderParams{Page: "auth"}, &uiPage); err != nil {
		t.Fatalf("page.render: %v", err)
	}
	if len(uiPage.Nodes) < 2 {
		t.Fatalf("page.render nodes = %+v", uiPage.Nodes)
	}
	var actRes pluginsdk.PageActionResult
	if err := srvConn.Call(ctx, pluginsdk.MethodPageAction, pluginsdk.PageActionParams{
		Page:   "auth",
		Action: "token",
		Values: map[string]any{"device": "kitchen", "name": "Маруся", "preset": "control", "actor": "assistant"},
	}, &actRes); err != nil {
		t.Fatalf("page.action: %v", err)
	}
	if actRes.Error != "" || actRes.Toast == "" || len(actRes.Nodes) < 2 {
		t.Fatalf("page.action = %+v", actRes)
	}
}
