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
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const defaultReleaseAPI = "https://api.github.com/repos/NikGob/music.nikgob/releases/latest"

// localManager installs, starts, stops, and pairs a managed nikgobd daemon on
// the server so everything can be operated solely from the admin panel.
type localManager struct {
	runCtx     context.Context
	runner     Runner
	httpClient *http.Client
	releaseAPI string
	logf       func(level, format string, args ...any)

	mu          sync.Mutex
	pluginDir   string
	stateDir    string
	cfg         Config
	dataDir     string
	configFile  string
	bridgeToken string
	proc        *exec.Cmd
	procDone    chan struct{}
	lastErr     string
}

func newLocalManager(runCtx context.Context, runner Runner, logf func(level, format string, args ...any)) *localManager {
	if logf == nil {
		logf = func(string, string, ...any) {}
	}
	return &localManager{
		runCtx:     runCtx,
		runner:     runner,
		httpClient: &http.Client{Timeout: 5 * time.Minute},
		releaseAPI: defaultReleaseAPI,
		logf:       logf,
	}
}

func (m *localManager) Configure(pluginDir, persistentDir string, cfg Config) {
	stateDir := strings.TrimSpace(persistentDir)
	if stateDir == "" {
		stateDir = strings.TrimSpace(os.Getenv("MARUSYA_PLUGIN_DATA_DIR"))
	}
	if stateDir == "" && pluginDir != "" {
		stateDir = filepath.Join(filepath.Dir(filepath.Clean(pluginDir)), ".data", "nikgob")
	}

	m.mu.Lock()
	m.pluginDir = pluginDir
	m.stateDir = stateDir
	m.cfg = cfg
	if strings.TrimSpace(cfg.DataDir) != "" {
		m.dataDir = expandHome(strings.TrimSpace(cfg.DataDir), os.Getenv("HOME"))
	} else if stateDir != "" {
		m.dataDir = filepath.Join(stateDir, "data")
	} else {
		m.dataDir = ResolveDataDir(cfg, os.Getenv)
	}
	if strings.TrimSpace(cfg.ConfigFile) != "" {
		m.configFile = expandHome(strings.TrimSpace(cfg.ConfigFile), os.Getenv("HOME"))
	} else {
		m.configFile = filepath.Join(m.dataDir, "nikgobd.toml")
	}
	dataDir := m.dataDir
	m.mu.Unlock()

	if pluginDir != "" && stateDir != "" && filepath.Clean(pluginDir) != filepath.Clean(stateDir) {
		migratePath(filepath.Join(pluginDir, "bin", "nikgobd"), filepath.Join(stateDir, "bin", "nikgobd"))
		if strings.TrimSpace(cfg.DataDir) == "" {
			migratePath(filepath.Join(pluginDir, "data"), dataDir)
		}
	}

	if cfg.autoStartEnabled() && m.BinPath() != "" {
		if err := m.Start(); err != nil {
			m.logf("warn", "nikgobd auto-start: %v", err)
		}
	}
}

func migratePath(src, dst string) {
	if _, err := os.Stat(dst); err == nil {
		return
	}
	if _, err := os.Stat(src); err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return
	}
	_ = os.Rename(src, dst)
}

func (m *localManager) BinPath() string {
	m.mu.Lock()
	cfg, pdir, sdir := m.cfg, m.pluginDir, m.stateDir
	m.mu.Unlock()
	if sdir != "" {
		if p := ResolveBin(cfg, sdir, os.Getenv); p != "" {
			return p
		}
	}
	return ResolveBin(cfg, pdir, os.Getenv)
}

func (m *localManager) managedBinPath() string {
	m.mu.Lock()
	dir := m.stateDir
	if dir == "" {
		dir = m.pluginDir
	}
	m.mu.Unlock()
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "bin", "nikgobd")
}

func (m *localManager) Status() Status {
	m.mu.Lock()
	dataDir := m.dataDir
	lastErr := m.lastErr
	procRunning := m.proc != nil
	m.mu.Unlock()

	bin := m.BinPath()
	st := ReadStatus(dataDir)
	st.Installed = bin != ""
	st.BinPath = bin
	if procRunning {
		st.Running = true
	}
	st.LastError = lastErr
	return st
}

func (m *localManager) ensureConfigFile() error {
	m.mu.Lock()
	cfgFile := m.configFile
	dataDir := m.dataDir
	devName := strings.TrimSpace(m.cfg.DeviceName)
	port := m.cfg.apiPort()
	m.mu.Unlock()

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dataDir, err)
	}
	if b, err := os.ReadFile(cfgFile); err == nil {
		text := string(b)
		if !strings.Contains(text, "api_address") {
			text = strings.TrimRight(text, "\n") + fmt.Sprintf("\napi_address = \"0.0.0.0\"\napi_port = %d\n", port)
			_ = os.WriteFile(cfgFile, []byte(text), 0o644)
		}
		return nil
	}
	if devName == "" {
		devName = "Маруся"
	}
	kind := "server"
	if runtime.GOARCH == "arm64" {
		kind = "pi"
	}
	content := fmt.Sprintf("data_dir = %q\nbackground_compute = false\nlog = \"info\"\napi = true\napi_address = \"0.0.0.0\"\napi_port = %d\nmesh = true\nname = %q\nkind = %q\n",
		dataDir, port, devName, kind)
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o755); err != nil {
		return err
	}
	return os.WriteFile(cfgFile, []byte(content), 0o644)
}

// ensureBridgeToken creates and caches an internal full API token for the
// audio bridge while nikgobd is stopped.
func (m *localManager) ensureBridgeToken(bin string) string {
	m.mu.Lock()
	dataDir := m.dataDir
	cfgFile := m.configFile
	cached := m.bridgeToken
	m.mu.Unlock()
	if cached != "" {
		return cached
	}
	tokPath := filepath.Join(dataDir, "bridge-token")
	if b, err := os.ReadFile(tokPath); err == nil {
		if tok := strings.TrimSpace(string(b)); tok != "" {
			m.mu.Lock()
			m.bridgeToken = tok
			m.mu.Unlock()
			return tok
		}
	}
	if ReadStatus(dataDir).Running {
		return ""
	}
	ctx, cancel := context.WithTimeout(m.runCtx, 15*time.Second)
	defer cancel()
	tok, err := CreateAPIToken(ctx, m.runner, Config{Nikgobd: bin, ConfigFile: cfgFile}, "marusya-bridge", "full", "owner")
	if err != nil {
		m.logf("warn", "bridge token: %v", err)
		return ""
	}
	_ = os.WriteFile(tokPath, []byte(tok+"\n"), 0o600)
	m.mu.Lock()
	m.bridgeToken = tok
	m.mu.Unlock()
	return tok
}

// BridgeInfo returns the local API URL, the LAN stream URL for speakers, and
// the internal bridge token.
func (m *localManager) BridgeInfo() (apiBase, streamBase, token, dataDir string) {
	m.mu.Lock()
	port := m.cfg.apiPort()
	host := strings.TrimSpace(m.cfg.StreamHost)
	tok := m.bridgeToken
	dir := m.dataDir
	m.mu.Unlock()
	if tok == "" && dir != "" {
		if b, err := os.ReadFile(filepath.Join(dir, "bridge-token")); err == nil {
			tok = strings.TrimSpace(string(b))
		}
	}
	if host == "" {
		host = detectLANIP()
	}
	apiBase = fmt.Sprintf("http://127.0.0.1:%d", port)
	if host != "" {
		streamBase = fmt.Sprintf("http://%s:%d", host, port)
	}
	return apiBase, streamBase, tok, dir
}

// Start launches the managed nikgobd daemon if it is installed and not running.
func (m *localManager) Start() error {
	bin := m.BinPath()
	if bin == "" {
		return errors.New("nikgobd не установлен — нажмите «Установить nikgobd»")
	}
	if err := m.ensureConfigFile(); err != nil {
		return err
	}
	m.mu.Lock()
	if m.proc != nil {
		m.mu.Unlock()
		return nil
	}
	cfgFile := m.configFile
	dataDir := m.dataDir
	m.lastErr = ""
	m.mu.Unlock()

	if ReadStatus(dataDir).Running {
		return nil // another nikgobd instance already holds the lock
	}

	m.ensureBridgeToken(bin)

	cmd := exec.Command(bin, "--config", cfgFile)
	cmd.Env = append(os.Environ(), "NIKGOBD_DATA_DIR="+dataDir, "NIKGOB_NO_AUDIO=1")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		m.setLastError(err.Error())
		return fmt.Errorf("не удалось запустить nikgobd: %w", err)
	}
	done := make(chan struct{})
	m.mu.Lock()
	m.proc = cmd
	m.procDone = done
	m.mu.Unlock()

	go func() {
		defer close(done)
		var lastLine string
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line != "" {
				lastLine = line
				m.logf("debug", "nikgobd: %s", line)
			}
		}
		err := cmd.Wait()
		m.mu.Lock()
		if m.proc == cmd {
			m.proc = nil
			m.procDone = nil
		}
		if err != nil && m.runCtx.Err() == nil {
			if lastLine != "" {
				m.lastErr = lastLine
			} else {
				m.lastErr = err.Error()
			}
		}
		m.mu.Unlock()
	}()

	// Stop child cleanly when plugin shuts down.
	go func() {
		select {
		case <-m.runCtx.Done():
			m.Stop()
		case <-done:
		}
	}()

	// Wait briefly for pair-code / lock file to appear or immediate crash.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			m.mu.Lock()
			le := m.lastErr
			m.mu.Unlock()
			if le != "" {
				return fmt.Errorf("nikgobd завершился сразу после запуска: %s", le)
			}
			return errors.New("nikgobd завершился сразу после запуска")
		default:
		}
		st := ReadStatus(dataDir)
		if st.Running && (st.Paired || st.PairCode != "") {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	return nil
}

// Stop terminates the managed nikgobd daemon if it is running.
func (m *localManager) Stop() {
	m.mu.Lock()
	cmd := m.proc
	done := m.procDone
	m.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

func (m *localManager) setLastError(msg string) {
	m.mu.Lock()
	m.lastErr = msg
	m.mu.Unlock()
}

// Pair runs `nikgobd pair <ticket>` against the server-managed nikgobd.
func (m *localManager) Pair(ctx context.Context, rawTicket string) (string, error) {
	bin := m.BinPath()
	if bin == "" {
		return "", errors.New("nikgobd не установлен — нажмите «Установить nikgobd»")
	}
	if err := m.ensureConfigFile(); err != nil {
		return "", err
	}
	m.mu.Lock()
	cfg := m.cfg
	cfg.Nikgobd = bin
	cfg.ConfigFile = m.configFile
	m.mu.Unlock()
	return PairWithTicket(ctx, m.runner, cfg, rawTicket)
}

// CreateToken issues an API token; if the managed daemon is running, it is
// briefly stopped and restarted automatically because nikgobd token requires
// exclusive access to settings.toml.
func (m *localManager) CreateToken(ctx context.Context, name, preset, actor string) (string, error) {
	bin := m.BinPath()
	if bin == "" {
		return "", errors.New("nikgobd не установлен — нажмите «Установить nikgobd»")
	}
	if err := m.ensureConfigFile(); err != nil {
		return "", err
	}
	m.mu.Lock()
	wasManaged := m.proc != nil
	cfg := m.cfg
	cfg.Nikgobd = bin
	cfg.ConfigFile = m.configFile
	m.mu.Unlock()

	if wasManaged {
		m.Stop()
		defer func() {
			if err := m.Start(); err != nil {
				m.logf("warn", "restart nikgobd after token: %v", err)
			}
		}()
	}
	return CreateAPIToken(ctx, m.runner, cfg, name, preset, actor)
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name        string `json:"name"`
	DownloadURL string `json:"browser_download_url"`
}

func nikgobdArch() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64", nil
	case "arm64":
		return "aarch64", nil
	default:
		return "", fmt.Errorf("архитектура %s не поддерживается готовыми сборками nikgobd", runtime.GOARCH)
	}
}

// Install downloads the latest nikgobd release tarball for the server's
// architecture, verifies SHA-256 against SHA256SUMS.txt (when present),
// extracts the nikgobd binary into <pluginDir>/bin/nikgobd, and starts it.
func (m *localManager) Install(ctx context.Context) (string, error) {
	arch, err := nikgobdArch()
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	customURL := strings.TrimSpace(m.cfg.ReleaseURL)
	m.mu.Unlock()

	var (
		assetURL   string
		assetName  string
		wantSHA256 string
		tagName    string
	)
	if customURL != "" {
		assetURL = customURL
		assetName = path.Base(customURL)
		tagName = "custom"
	} else {
		rel, err := m.fetchLatestRelease(ctx)
		if err != nil {
			return "", err
		}
		tagName = rel.TagName
		suffix := "-linux-" + arch + ".tar.gz"
		var sumsURL string
		for _, a := range rel.Assets {
			if strings.HasPrefix(a.Name, "nikgobd-") && strings.HasSuffix(a.Name, suffix) {
				assetURL = a.DownloadURL
				assetName = a.Name
			}
			if a.Name == "SHA256SUMS.txt" {
				sumsURL = a.DownloadURL
			}
		}
		if assetURL == "" {
			return "", fmt.Errorf("в релизе %s не найден архив nikgobd-*%s", rel.TagName, suffix)
		}
		if sumsURL != "" {
			wantSHA256, err = m.fetchExpectedSHA256(ctx, sumsURL, assetName)
			if err != nil {
				return "", err
			}
		}
	}

	tmpTar, err := m.downloadAndVerify(ctx, assetURL, wantSHA256)
	if err != nil {
		return "", err
	}
	defer os.Remove(tmpTar)

	m.Stop()
	dest := m.managedBinPath()
	if err := extractNikgobdBinary(tmpTar, dest); err != nil {
		return "", err
	}
	m.setLastError("")
	if err := m.Start(); err != nil {
		return fmt.Sprintf("nikgobd %s установлен (%s), но не запустился: %v", tagName, dest, err), nil
	}
	return fmt.Sprintf("nikgobd %s установлен и запущен", tagName), nil
}

func (m *localManager) fetchLatestRelease(ctx context.Context) (ghRelease, error) {
	var rel ghRelease
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.releaseAPI, nil)
	if err != nil {
		return rel, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "marusya-nikgob-plugin")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return rel, fmt.Errorf("запрос GitHub Releases: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return rel, fmt.Errorf("GitHub Releases ответил %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return rel, fmt.Errorf("разбор ответа GitHub Releases: %w", err)
	}
	return rel, nil
}

func (m *localManager) fetchExpectedSHA256(ctx context.Context, sumsURL, assetName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "marusya-nikgob-plugin")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("скачивание SHA256SUMS.txt: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("SHA256SUMS.txt ответил %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == assetName {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("хеш для %s не найден в SHA256SUMS.txt", assetName)
}

func (m *localManager) downloadAndVerify(ctx context.Context, url, wantSHA256 string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "marusya-nikgob-plugin")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("скачивание nikgobd: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("скачивание nikgobd: HTTP %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp("", "nikgobd-*.tar.gz")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", fmt.Errorf("сохранение архива: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	if wantSHA256 != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if got != wantSHA256 {
			os.Remove(tmpName)
			return "", fmt.Errorf("контрольная сумма SHA-256 не совпала (%s != %s)", got, wantSHA256)
		}
	}
	return tmpName, nil
}

func extractNikgobdBinary(tarGzPath, destPath string) error {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("бинарник nikgobd не найден внутри архива")
		}
		if err != nil {
			return fmt.Errorf("tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if path.Base(hdr.Name) != "nikgobd" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return err
		}
		tmp := destPath + ".tmp"
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			os.Remove(tmp)
			return err
		}
		if err := out.Close(); err != nil {
			os.Remove(tmp)
			return err
		}
		return os.Rename(tmp, destPath)
	}
}
