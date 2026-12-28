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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	setupServer(ctx, srvPlugin, runner)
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
	if len(uiPage.Nodes) < 1 {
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
	if actRes.Error != "" || actRes.Toast == "" || len(actRes.Nodes) < 1 {
		t.Fatalf("page.action = %+v", actRes)
	}
}

func TestLocalManagerInstallAndVerify(t *testing.T) {
	arch, err := nikgobdArch()
	if err != nil {
		t.Skip(err)
	}
	assetName := "nikgobd-0.2.5-linux-" + arch + ".tar.gz"
	// Build a fake tar.gz containing a shell script as "nikgobd".
	var tarBuf bytes.Buffer
	gz := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gz)
	fakeBin := []byte("#!/bin/sh\nexec sleep 30\n")
	if err := tw.WriteHeader(&tar.Header{Name: "nikgobd-0.2.5/nikgobd", Mode: 0o755, Size: int64(len(fakeBin))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(fakeBin); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	tarBytes := tarBuf.Bytes()
	sum := sha256.Sum256(tarBytes)
	sumHex := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release":
			_ = json.NewEncoder(w).Encode(ghRelease{
				TagName: "v0.2.5",
				Assets: []ghAsset{
					{Name: assetName, DownloadURL: srv.URL + "/" + assetName},
					{Name: "SHA256SUMS.txt", DownloadURL: srv.URL + "/SHA256SUMS.txt"},
				},
			})
		case "/SHA256SUMS.txt":
			_, _ = w.Write([]byte(sumHex + "  " + assetName + "\n"))
		case "/" + assetName:
			_, _ = w.Write(tarBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	root := t.TempDir()
	pluginDir := filepath.Join(root, "nikgob")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mgr := newLocalManager(ctx, execRunner{}, nil)
	mgr.releaseAPI = srv.URL + "/release"
	mgr.Configure(pluginDir, "", Config{})
	defer mgr.Stop()

	if mgr.Status().Installed {
		t.Fatal("expected not installed initially")
	}
	msg, err := mgr.Install(ctx)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !strings.Contains(msg, "v0.2.5") {
		t.Errorf("msg = %q", msg)
	}
	st := mgr.Status()
	if !st.Installed || !st.Running {
		t.Fatalf("after Install status = %+v", st)
	}
	mgr.Stop()
	if mgr.Status().Running {
		t.Fatal("expected Running=false after Stop")
	}

	// Simulate a plugin archive update that wipes and recreates pluginDir.
	if err := os.RemoveAll(pluginDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mgr2 := newLocalManager(ctx, execRunner{}, nil)
	mgr2.Configure(pluginDir, "", Config{})
	defer mgr2.Stop()
	st2 := mgr2.Status()
	if !st2.Installed || !st2.Running {
		t.Fatalf("after pluginDir replacement expected nikgobd to persist, got %+v", st2)
	}
}

type fakeCommander struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeCommander) Command(_ context.Context, device, action string, args map[string]any) (map[string]any, error) {
	b, _ := json.Marshal(args)
	f.mu.Lock()
	f.calls = append(f.calls, device+" "+action+" "+string(b))
	f.mu.Unlock()
	return map[string]any{}, nil
}

func TestAudioBridgeStateTransitions(t *testing.T) {
	ctx := context.Background()
	var apiMu sync.Mutex
	var apiCalls []string
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/player/") {
			apiMu.Lock()
			apiCalls = append(apiCalls, r.Method+" "+r.URL.Path)
			apiMu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.Contains(r.URL.Path, "/t1/audio") {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer mediaSrv.Close()

	local := newLocalManager(ctx, execRunner{}, nil)
	local.Configure(t.TempDir(), t.TempDir(), Config{})
	cmd := &fakeCommander{}
	br := newAudioBridge(local, cmd, nil)
	br.SetTargetDevice("vk-mini")

	br.applyState(ctx, PlayerState{
		Status: "playing",
		Track:  &NowTrack{ID: "t1", Title: "Song 1", Artists: []string{"Artist"}},
		Volume: 0.7,
	}, mediaSrv.URL, "tok123")

	// Buffered pause event from our own pause-while-loading must be ignored.
	br.applyState(ctx, PlayerState{
		Status: "paused",
		Track:  &NowTrack{ID: "t1", Title: "Song 1"},
		AtMs:   time.Now().UnixMilli(),
		Volume: 0.7,
	}, mediaSrv.URL, "tok123")

	br.applyState(ctx, PlayerState{
		Status: "paused",
		Track:  &NowTrack{ID: "t1", Title: "Song 1"},
		Volume: 0.7,
	}, mediaSrv.URL, "tok123")

	br.applyState(ctx, PlayerState{
		Status: "playing",
		Track:  &NowTrack{ID: "t1", Title: "Song 1"},
		Volume: 0.5,
	}, mediaSrv.URL, "tok123")

	// Track not in local library (e.g. Sound-only mode) falls back to media.play_search.
	br.applyState(ctx, PlayerState{
		Status: "playing",
		Track:  &NowTrack{ID: "t2", Title: "ice cream", Artists: []string{"akkiemi"}},
		Volume: 0.5,
	}, mediaSrv.URL, "tok123")

	br.applyState(ctx, PlayerState{
		Status: "stopped",
		Volume: 0.5,
	}, mediaSrv.URL, "tok123")

	want := []string{
		`vk-mini media.play_url {"url":"` + mediaSrv.URL + `/v1/media/tracks/t1/audio?token=tok123"}`,
		`vk-mini media.control {"operation":"pause"}`,
		`vk-mini media.control {"operation":"play"}`,
		`vk-mini volume.set {"level":50}`,
		`vk-mini media.control {"operation":"stop"}`,
		`vk-mini media.play_search {"query":"akkiemi ice cream"}`,
		`vk-mini media.control {"operation":"stop"}`,
	}
	if !reflect.DeepEqual(cmd.calls, want) {
		t.Fatalf("bridge calls =\n%v\nwant:\n%v", cmd.calls, want)
	}
	wantAPI := []string{
		"POST /v1/player/pause",
		"POST /v1/player/seek",
		"POST /v1/player/resume",
		"POST /v1/player/pause",
		"POST /v1/player/seek",
		"POST /v1/player/resume",
	}
	if !reflect.DeepEqual(apiCalls, wantAPI) {
		t.Fatalf("nikgobd API calls = %v; want %v", apiCalls, wantAPI)
	}
}

func TestScoreAudioMeta(t *testing.T) {
	wrong := audioMeta{Title: "Gimme The Loot", Artist: "Big Baby Tape", DurationMs: 140000}
	right := audioMeta{Title: "cannibalism", Artist: "animegirl88", DurationMs: 113000}
	if s := scoreAudioMeta(wrong, "cannibalism", []string{"animegirl88"}, 113000); s != 0 {
		t.Fatalf("wrong track scored %d, want 0", s)
	}
	if s := scoreAudioMeta(right, "cannibalism", []string{"animegirl88"}, 113000); s < 140 {
		t.Fatalf("right track scored %d, want >= 140", s)
	}
}

func TestAudioBridgeDuckingAndAutoNext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nextCh := make(chan struct{}, 1)
	var apiMu sync.Mutex
	var apiCalls []string
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/player/") {
			apiMu.Lock()
			apiCalls = append(apiCalls, r.Method+" "+r.URL.Path)
			apiMu.Unlock()
			if r.URL.Path == "/v1/player/next" {
				select {
				case nextCh <- struct{}{}:
				default:
				}
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.Contains(r.URL.Path, "/t1/audio") {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer mediaSrv.Close()

	local := newLocalManager(ctx, execRunner{}, nil)
	local.Configure(t.TempDir(), t.TempDir(), Config{})
	cmd := &fakeCommander{}
	br := newAudioBridge(local, cmd, nil)
	br.SetTargetDevice("vk-mini")

	// Start a short track (duration 500ms, already at 400ms).
	br.applyState(ctx, PlayerState{
		Status:     "playing",
		Track:      &NowTrack{ID: "t1", Title: "Short", Artists: []string{"Artist"}},
		PositionMs: 400,
		DurationMs: 500,
		Rate:       1.0,
		Volume:     0.5,
	}, mediaSrv.URL, "tok123")

	// Speaker starts speaking (e.g. marusya-ask) -> must pause nikgobd and cancel auto-next.
	br.OnSpeakerState(ctx, "vk-mini", "speaking")
	// Speaker returns to idle -> must resume nikgobd.
	br.OnSpeakerState(ctx, "vk-mini", "idle")

	// Simulate nikgobd resuming after idle so auto-next timer is re-armed.
	br.applyState(ctx, PlayerState{
		Status:     "paused",
		Track:      &NowTrack{ID: "t1", Title: "Short"},
		PositionMs: 400,
		DurationMs: 500,
		Volume:     0.5,
	}, mediaSrv.URL, "tok123")
	br.applyState(ctx, PlayerState{
		Status:     "playing",
		Track:      &NowTrack{ID: "t1", Title: "Short"},
		PositionMs: 400,
		DurationMs: 500,
		Rate:       1.0,
		Volume:     0.5,
	}, mediaSrv.URL, "tok123")

	select {
	case <-nextCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected POST /v1/player/next when track ended")
	}

	apiMu.Lock()
	got := append([]string(nil), apiCalls...)
	apiMu.Unlock()
	// Must contain pause+resume from speaker ducking and next from track end.
	joined := strings.Join(got, ",")
	if !strings.Contains(joined, "POST /v1/player/pause,POST /v1/player/resume") {
		t.Fatalf("expected duck pause+resume in %v", got)
	}
	if got[len(got)-1] != "POST /v1/player/next" {
		t.Fatalf("last call = %q, want POST /v1/player/next (all: %v)", got[len(got)-1], got)
	}
}

type recordedMetric struct {
	kind   string
	name   string
	value  float64
	labels map[string]string
}

type fakeMetricCommander struct {
	mu      sync.Mutex
	failErr error
	metrics []recordedMetric
}

func (f *fakeMetricCommander) Command(ctx context.Context, device, action string, args map[string]any) (map[string]any, error) {
	f.mu.Lock()
	err := f.failErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (f *fakeMetricCommander) record(kind, name string, value float64, labels map[string]string) {
	cp := make(map[string]string, len(labels))
	for k, v := range labels {
		cp[k] = v
	}
	f.mu.Lock()
	f.metrics = append(f.metrics, recordedMetric{kind: kind, name: name, value: value, labels: cp})
	f.mu.Unlock()
}

func (f *fakeMetricCommander) MetricInc(name string, delta float64, labels map[string]string, help string) {
	f.record("counter", name, delta, labels)
}

func (f *fakeMetricCommander) MetricSet(name string, value float64, labels map[string]string, help string) {
	f.record("gauge", name, value, labels)
}

func (f *fakeMetricCommander) MetricObserve(name string, value float64, labels map[string]string, help string, buckets []float64) {
	f.record("histogram", name, value, labels)
}

func (f *fakeMetricCommander) has(kind, name, labelK, labelV string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.metrics {
		if m.kind != kind || m.name != name {
			continue
		}
		if labelK == "" || m.labels[labelK] == labelV {
			return true
		}
	}
	return false
}

func TestAudioBridgeMetrics(t *testing.T) {
	ctx := context.Background()
	payload := bytes.Repeat([]byte("A"), 4096)
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/player/"):
			w.WriteHeader(http.StatusOK)
		case strings.Contains(r.URL.Path, "/ok/audio"):
			w.Header().Set("Content-Type", "audio/mpeg")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(payload)
			}
		case strings.Contains(r.URL.Path, "/bad/audio"):
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mediaSrv.Close()

	port := mediaSrv.Listener.Addr().(*net.TCPAddr).Port
	dataDir := t.TempDir()
	cacheDir := filepath.Join(dataDir, "cache", "remote")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cacheFile := filepath.Join(cacheDir, "track.mp3")
	if err := os.WriteFile(cacheFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	local := newLocalManager(ctx, execRunner{}, nil)
	local.Configure(t.TempDir(), dataDir, Config{APIPort: port, DataDir: dataDir})
	cmd := &fakeMetricCommander{}
	br := newAudioBridge(local, cmd, nil)
	br.SetTargetDevice("vk-mini")

	// 1. Proxy streaming from local cache file.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/audio/track.mp3?file="+url.QueryEscape(cacheFile), nil)
	br.handleProxyAudio(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != len(payload) {
		t.Fatalf("cache proxy = %d (%d bytes), want 200 (%d bytes)", rec.Code, rec.Body.Len(), len(payload))
	}

	// 2. Proxy streaming from upstream (200 OK) and upstream error (500).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/audio/track.mp3?track=ok", nil)
	br.handleProxyAudio(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != len(payload) {
		t.Fatalf("upstream proxy = %d (%d bytes), want 200 (%d bytes)", rec.Code, rec.Body.Len(), len(payload))
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/audio/track.mp3?track=bad", nil)
	br.handleProxyAudio(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("bad upstream proxy = %d, want 500", rec.Code)
	}

	// 3. Track start success and speaker command failure.
	br.applyState(ctx, PlayerState{
		Status: "playing",
		Track:  &NowTrack{ID: "ok", Title: "Song", Artists: []string{"Artist"}},
		Volume: 0.5,
	}, mediaSrv.URL, "tok")

	cmd.mu.Lock()
	cmd.failErr = errors.New("speaker offline")
	cmd.mu.Unlock()
	br.applyState(ctx, PlayerState{
		Status: "playing",
		Track:  &NowTrack{ID: "ok2", Title: "Song 2", Artists: []string{"Artist"}},
		Volume: 0.5,
	}, mediaSrv.URL, "tok")

	checks := []struct {
		kind, name, k, v string
	}{
		{"gauge", "active_streams", "", ""},
		{"counter", "stream_bytes_total", "source", "cache"},
		{"gauge", "stream_speed_bytes_per_sec", "source", "cache"},
		{"histogram", "stream_throughput_bytes_per_sec", "source", "cache"},
		{"counter", "stream_bytes_total", "source", "upstream"},
		{"gauge", "stream_speed_bytes_per_sec", "source", "upstream"},
		{"counter", "playback_errors_total", "stage", "proxy_upstream"},
		{"histogram", "track_probe_duration_seconds", "kind", "upstream"},
		{"histogram", "track_start_duration_seconds", "source", "upstream"},
		{"counter", "tracks_started_total", "source", "upstream"},
		{"counter", "playback_errors_total", "stage", "speaker_cmd"},
	}
	for _, c := range checks {
		if !cmd.has(c.kind, c.name, c.k, c.v) {
			t.Errorf("missing metric %s %s{%s=%q}", c.kind, c.name, c.k, c.v)
		}
	}
}
