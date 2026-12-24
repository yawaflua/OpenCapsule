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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Config holds the plugin settings from plugin.json / web panel.
type Config struct {
	Nikgobd      string `json:"nikgobd"`
	ConfigFile   string `json:"config_file"`
	DataDir      string `json:"data_dir"`
	DeviceName   string `json:"device_name"`
	TargetDevice string `json:"target_device"`
	StreamHost   string `json:"stream_host"`
	APIPort      int    `json:"api_port"`
	ReleaseURL   string `json:"release_url"`
	AutoStart    *bool  `json:"auto_start,omitempty"`
	PollSeconds  int    `json:"poll_seconds"`
}

func (c Config) autoStartEnabled() bool {
	return c.AutoStart == nil || *c.AutoStart
}

func (c Config) apiPort() int {
	if c.APIPort > 0 && c.APIPort <= 65535 {
		return c.APIPort
	}
	return 47210
}

// Member describes one device certificate inside nikgobd's mesh/ring.json.
type Member struct {
	Node  string `json:"node"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Scope string `json:"scope"`
}

// Status is the authorization state of nikgobd on a host.
type Status struct {
	Installed bool     `json:"installed"`
	BinPath   string   `json:"bin_path,omitempty"`
	Running   bool     `json:"running"`
	Paired    bool     `json:"paired"`
	PairCode  string   `json:"pair_code,omitempty"`
	Ring      string   `json:"ring,omitempty"`
	NodeID    string   `json:"node_id,omitempty"`
	Name      string   `json:"name,omitempty"`
	Kind      string   `json:"kind,omitempty"`
	Scope     string   `json:"scope,omitempty"`
	Members   []Member `json:"members,omitempty"`
	DataDir   string   `json:"data_dir,omitempty"`
	LastError string   `json:"last_error,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

// Equal reports whether two statuses differ in meaningful fields (ignoring UpdatedAt).
func (s Status) Equal(o Status) bool {
	return s.Installed == o.Installed &&
		s.BinPath == o.BinPath &&
		s.Running == o.Running &&
		s.Paired == o.Paired &&
		s.PairCode == o.PairCode &&
		s.Ring == o.Ring &&
		s.NodeID == o.NodeID &&
		s.Name == o.Name &&
		s.Kind == o.Kind &&
		s.Scope == o.Scope &&
		s.DataDir == o.DataDir &&
		s.LastError == o.LastError &&
		slices.Equal(s.Members, o.Members)
}

// WireMessage is sent between the speaker half and the server half via plugin.send.
type WireMessage struct {
	Kind    string  `json:"kind"` // "status", "request", "reply", "speaker_state"
	ID      string  `json:"id,omitempty"`
	Action  string  `json:"action,omitempty"` // "refresh", "pair", "token"
	State   string  `json:"state,omitempty"`
	Ticket  string  `json:"ticket,omitempty"`
	Name    string  `json:"name,omitempty"`
	Preset  string  `json:"preset,omitempty"`
	Actor   string  `json:"actor,omitempty"`
	OK      bool    `json:"ok,omitempty"`
	Message string  `json:"message,omitempty"`
	Token   string  `json:"token,omitempty"`
	Error   string  `json:"error,omitempty"`
	Status  *Status `json:"status,omitempty"`
}

// Runner executes the nikgobd binary; abstracted so tests can stub CLI calls.
type Runner interface {
	Run(ctx context.Context, bin string, args ...string) (string, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text != "" {
			return text, fmt.Errorf("%s: %w", text, err)
		}
		return "", err
	}
	return text, nil
}

// ResolveDataDir determines nikgobd's data directory using the same precedence
// as nikgobd itself: explicit plugin config, NIKGOBD_DATA_DIR, data_dir inside
// nikgobd.toml, and finally $XDG_DATA_HOME/nikgobd (~/.local/share/nikgobd).
func ResolveDataDir(cfg Config, getenv func(string) string) string {
	home := getenv("HOME")
	if v := strings.TrimSpace(cfg.DataDir); v != "" {
		return expandHome(v, home)
	}
	if v := strings.TrimSpace(getenv("NIKGOBD_DATA_DIR")); v != "" {
		return expandHome(v, home)
	}
	cfgPath := strings.TrimSpace(cfg.ConfigFile)
	if cfgPath != "" {
		cfgPath = expandHome(cfgPath, home)
	} else {
		cfgDir := strings.TrimSpace(getenv("XDG_CONFIG_HOME"))
		if cfgDir == "" && home != "" {
			cfgDir = filepath.Join(home, ".config")
		}
		if cfgDir != "" {
			cfgPath = filepath.Join(cfgDir, "nikgob", "nikgobd.toml")
		}
	}
	if cfgPath != "" {
		if dir := readTOMLDataDir(cfgPath); dir != "" {
			return expandHome(dir, home)
		}
	}
	dataHome := strings.TrimSpace(getenv("XDG_DATA_HOME"))
	if dataHome == "" && home != "" {
		dataHome = filepath.Join(home, ".local", "share")
	}
	if dataHome != "" {
		return filepath.Join(dataHome, "nikgobd")
	}
	return "nikgobd-data"
}

func expandHome(p, home string) string {
	if home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

// readTOMLDataDir extracts a top-level `data_dir = "..."` string from nikgobd.toml
// without pulling in a TOML dependency for the static arm64 binary.
func readTOMLDataDir(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			break // data_dir is always top-level in nikgobd.toml
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "data_dir" {
			continue
		}
		v = strings.TrimSpace(v)
		if idx := strings.IndexByte(v, '#'); idx >= 0 && !strings.HasPrefix(v, `"`) && !strings.HasPrefix(v, `'`) {
			v = strings.TrimSpace(v[:idx])
		}
		if strings.HasPrefix(v, `"`) {
			if end := findClosingQuote(v[1:]); end >= 0 {
				if u, err := strconv.Unquote(v[:end+2]); err == nil {
					return strings.TrimSpace(u)
				}
			}
		} else if strings.HasPrefix(v, `'`) {
			if end := strings.IndexByte(v[1:], '\''); end >= 0 {
				return strings.TrimSpace(v[1 : end+1])
			}
		}
	}
	return ""
}

func findClosingQuote(s string) int {
	escaped := false
	for i := 0; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return i
		}
	}
	return -1
}

type ringFile struct {
	Ring    string       `json:"ring"`
	Me      ringCert     `json:"me"`
	Members []ringCert   `json:"members"`
	Revoked []ringRevoke `json:"revoked"`
}

type ringCert struct {
	Node     string `json:"node"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Scope    string `json:"scope"`
	IssuedMs int64  `json:"issued_ms"`
}

type ringRevoke struct {
	Node      string `json:"node"`
	RevokedMs int64  `json:"revoked_ms"`
}

// ReadStatus inspects nikgobd's data directory for lock, ring membership, and
// headless 6-digit pairing code.
func ReadStatus(dataDir string) Status {
	st := Status{
		Running:   isLocked(filepath.Join(dataDir, "nikgobd.lock")),
		DataDir:   dataDir,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	meshDir := filepath.Join(dataDir, "mesh")
	if b, err := os.ReadFile(filepath.Join(meshDir, "ring.json")); err == nil {
		var rf ringFile
		if json.Unmarshal(b, &rf) == nil && rf.Ring != "" && rf.Me.Node != "" {
			revoked := map[string]int64{}
			for _, r := range rf.Revoked {
				if r.RevokedMs > revoked[r.Node] {
					revoked[r.Node] = r.RevokedMs
				}
			}
			if rev, ok := revoked[rf.Me.Node]; !ok || rev < rf.Me.IssuedMs {
				st.Paired = true
				st.Ring = rf.Ring
				st.NodeID = rf.Me.Node
				st.Name = rf.Me.Name
				st.Kind = rf.Me.Kind
				st.Scope = rf.Me.Scope
				for _, m := range rf.Members {
					if rev, ok := revoked[m.Node]; ok && rev >= m.IssuedMs {
						continue
					}
					st.Members = append(st.Members, Member{
						Node:  m.Node,
						Name:  m.Name,
						Kind:  m.Kind,
						Scope: m.Scope,
					})
				}
			}
		}
	}
	if !st.Paired {
		if b, err := os.ReadFile(filepath.Join(meshDir, "pair-code")); err == nil {
			code := strings.TrimSpace(string(b))
			if isSixDigits(code) {
				st.PairCode = code
			}
		}
	}
	return st
}

func isSixDigits(s string) bool {
	if len(s) != 6 {
		return false
	}
	for i := 0; i < 6; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isLocked probes whether another process holds an exclusive flock on path,
// matching nikgobd's DataLock.
func isLocked(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// ExtractTicket normalizes user input that may be a bare music.nikgob invite
// ticket (nkm1...) or a pasted command such as `nikgobd pair nkm1...`.
func ExtractTicket(raw string) (string, error) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return "", errors.New("укажите тикет приглашения")
	}
	for _, f := range fields {
		token := strings.Trim(f, `"'`+"`")
		if strings.HasPrefix(token, "nkm1") && len(token) > 8 {
			return token, nil
		}
	}
	if len(fields) == 1 {
		token := strings.Trim(fields[0], `"'`+"`")
		if token != "" && !strings.HasPrefix(token, "-") {
			return token, nil
		}
	}
	return "", errors.New("не удалось найти тикет приглашения (ожидается строка вида nkm1...)")
}

// ResolveBin locates the nikgobd binary: explicit config path, managed binary
// inside pluginDir/bin/nikgobd, $PATH, ~/.local/bin/nikgobd, or /usr/local/bin/nikgobd.
func ResolveBin(cfg Config, pluginDir string, getenv func(string) string) string {
	home := getenv("HOME")
	explicit := strings.TrimSpace(cfg.Nikgobd)
	if explicit != "" && explicit != "nikgobd" {
		p := expandHome(explicit, home)
		if isExecutableFile(p) {
			return p
		}
		if lp, err := exec.LookPath(p); err == nil {
			return lp
		}
		return p
	}
	if pluginDir != "" {
		managed := filepath.Join(pluginDir, "bin", "nikgobd")
		if isExecutableFile(managed) {
			return managed
		}
	}
	if lp, err := exec.LookPath("nikgobd"); err == nil {
		return lp
	}
	for _, cand := range []string{
		expandHome("~/.local/bin/nikgobd", home),
		"/usr/local/bin/nikgobd",
	} {
		if cand != "" && isExecutableFile(cand) {
			return cand
		}
	}
	return ""
}

func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
}

// PairWithTicket runs `nikgobd pair <ticket>` (with optional --config).
func PairWithTicket(ctx context.Context, runner Runner, cfg Config, rawTicket string) (string, error) {
	ticket, err := ExtractTicket(rawTicket)
	if err != nil {
		return "", err
	}
	bin := strings.TrimSpace(cfg.Nikgobd)
	if bin == "" {
		bin = "nikgobd"
	} else {
		bin = expandHome(bin, os.Getenv("HOME"))
	}
	args := []string{"pair", ticket}
	if cfgPath := strings.TrimSpace(cfg.ConfigFile); cfgPath != "" {
		args = append(args, "--config", expandHome(cfgPath, os.Getenv("HOME")))
	}
	out, err := runner.Run(ctx, bin, args...)
	if err != nil {
		return "", fmt.Errorf("nikgobd pair: %w", err)
	}
	if out == "" {
		return "Устройство привязано к Межсети", nil
	}
	return out, nil
}

var (
	validPresets = map[string]bool{"": true, "control": true, "full": true, "read": true}
	validActors  = map[string]bool{"": true, "owner": true, "assistant": true, "agent": true, "guest": true}
)

// CreateAPIToken runs `nikgobd token <name> [preset] [actor]`.
func CreateAPIToken(ctx context.Context, runner Runner, cfg Config, name, preset, actor string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("укажите имя токена")
	}
	preset = strings.ToLower(strings.TrimSpace(preset))
	if !validPresets[preset] {
		return "", fmt.Errorf("неизвестный уровень прав %q (допустимо: control, full, read)", preset)
	}
	actor = strings.ToLower(strings.TrimSpace(actor))
	if !validActors[actor] {
		return "", fmt.Errorf("неизвестная роль %q (допустимо: owner, assistant, agent, guest)", actor)
	}
	bin := strings.TrimSpace(cfg.Nikgobd)
	if bin == "" {
		bin = "nikgobd"
	}
	args := []string{"token", name}
	if preset != "" {
		args = append(args, preset)
		if actor != "" {
			args = append(args, actor)
		}
	} else if actor != "" {
		args = append(args, "control", actor)
	}
	if cfgPath := strings.TrimSpace(cfg.ConfigFile); cfgPath != "" {
		args = append(args, "--config", expandHome(cfgPath, os.Getenv("HOME")))
	}
	out, err := runner.Run(ctx, bin, args...)
	if err != nil {
		return "", fmt.Errorf("nikgobd token: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	secret := strings.TrimSpace(lines[len(lines)-1])
	if secret == "" {
		return "", errors.New("nikgobd не вернул токен")
	}
	return secret, nil
}
