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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// PlayerState mirrors the subset of nikgobd's GET /v1/state & /v1/events JSON.
type PlayerState struct {
	Status     string    `json:"status"` // "playing", "paused", "buffering", "stopped"
	Track      *NowTrack `json:"track"`
	PositionMs int64     `json:"position_ms"`
	DurationMs int64     `json:"duration_ms,omitempty"`
	AtMs       int64     `json:"at_ms"`
	Rate       float64   `json:"rate"`
	Volume     float64   `json:"volume"`
	Muted      bool      `json:"muted"`
}

// NowTrack is the currently loaded track in nikgobd.
type NowTrack struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Artists []string `json:"artists"`
	Album   string   `json:"album,omitempty"`
}

// SpeakerCommander executes speaker actions; abstracted for tests.
type SpeakerCommander interface {
	Command(ctx context.Context, device, action string, args map[string]any) (map[string]any, error)
}

// MetricReporter is optionally satisfied by SpeakerCommander (such as
// *pluginsdk.Plugin) to export custom Prometheus metrics via marusya-server.
type MetricReporter interface {
	MetricInc(name string, delta float64, labels map[string]string, help string)
	MetricSet(name string, value float64, labels map[string]string, help string)
	MetricObserve(name string, value float64, labels map[string]string, help string, buckets []float64)
}

const seekJumpMs = 2500.0

var (
	streamSpeedBuckets = []float64{32_000, 64_000, 128_000, 256_000, 512_000, 1_000_000, 2_000_000, 5_000_000, 10_000_000}
	timingBuckets      = []float64{0.02, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 25}
)

// audioBridge subscribes to nikgobd's /v1/events SSE stream and mirrors track
// playback, seek, pause/resume/stop, and volume to the selected Marusya speaker.
// It also runs a loopback HTTP server so marusya-server's yt-dlp/ffmpeg can
// stream both local Library tracks and Sound-only cache/remote tracks, with
// seek support via ffmpeg -ss.
type audioBridge struct {
	local         *localManager
	cmd           SpeakerCommander
	metrics       MetricReporter
	client        *http.Client
	logf          func(level, format string, args ...any)
	activeStreams atomic.Int64

	mu               sync.Mutex
	targetDevice     string
	lastTrackID      string
	lastStatus       string
	lastPosMs        int64
	lastAtMs         int64
	lastRate         float64
	lastVol          int
	playingOnSpeaker bool
	canSeek          bool
	duckedBySpeaker  bool
	ignoreBeforeAtMs int64
	hasState         bool
	current          PlayerState
	currentDurMs     int64
	connected        bool
	lastErr          string
	proxyBase        string
	mediaSrv         *http.Server
	apiBase          string
	apiToken         string
	endTimer         *time.Timer
	playGen          uint64
	metaCache        map[string]audioMeta
	trackFileCache   map[string]string
}

type audioMeta struct {
	Title      string
	Artist     string
	DurationMs int64
}

func newAudioBridge(local *localManager, cmd SpeakerCommander, logf func(level, format string, args ...any)) *audioBridge {
	if logf == nil {
		logf = func(string, string, ...any) {}
	}
	metrics, _ := cmd.(MetricReporter)
	return &audioBridge{
		local:          local,
		cmd:            cmd,
		metrics:        metrics,
		client:         &http.Client{},
		logf:           logf,
		lastVol:        -1,
		metaCache:      map[string]audioMeta{},
		trackFileCache: map[string]string{},
	}
}

func (b *audioBridge) metricInc(name string, delta float64, labels map[string]string, help string) {
	if b.metrics != nil {
		b.metrics.MetricInc(name, delta, labels, help)
	}
}

func (b *audioBridge) metricSet(name string, value float64, labels map[string]string, help string) {
	if b.metrics != nil {
		b.metrics.MetricSet(name, value, labels, help)
	}
}

func (b *audioBridge) metricObserve(name string, value float64, labels map[string]string, help string, buckets []float64) {
	if b.metrics != nil {
		b.metrics.MetricObserve(name, value, labels, help, buckets)
	}
}

func (b *audioBridge) recordPlaybackError(stage string) {
	b.metricInc("playback_errors_total", 1, map[string]string{"stage": stage}, "Playback and streaming errors by stage.")
}

func (b *audioBridge) recordStreamTransfer(source string, bytes int64, elapsed time.Duration) {
	if bytes <= 0 {
		return
	}
	labels := map[string]string{"source": source}
	b.metricInc("stream_bytes_total", float64(bytes), labels, "Audio bytes streamed through the nikgob proxy.")
	if secs := elapsed.Seconds(); secs > 0 {
		bps := float64(bytes) / secs
		b.metricSet("stream_speed_bytes_per_sec", bps, labels, "Latest audio streaming speed in bytes per second.")
		b.metricObserve("stream_throughput_bytes_per_sec", bps, labels, "Distribution of audio streaming speeds in bytes per second.", streamSpeedBuckets)
	}
}

type countingResponseWriter struct {
	http.ResponseWriter
	bytes  int64
	status int
}

func (cw *countingResponseWriter) WriteHeader(code int) {
	cw.status = code
	cw.ResponseWriter.WriteHeader(code)
}

func (cw *countingResponseWriter) Write(p []byte) (int, error) {
	if cw.status == 0 {
		cw.status = http.StatusOK
	}
	n, err := cw.ResponseWriter.Write(p)
	cw.bytes += int64(n)
	return n, err
}

func (b *audioBridge) startProxy(ctx context.Context) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.logf("warn", "nikgob bridge proxy listen: %v", err)
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/audio/", b.handleProxyAudio)
	srv := &http.Server{Handler: mux}
	b.mu.Lock()
	b.proxyBase = "http://" + ln.Addr().String()
	b.mediaSrv = srv
	b.mu.Unlock()

	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		_ = srv.Serve(ln)
	}()
}

// handleProxyAudio serves a track to marusya-server's yt-dlp/ffmpeg from either
// nikgobd's /v1/media/tracks/<id>/audio or <data_dir>/cache/remote/, applying
// ffmpeg -ss when seek_ms > 0.
func (b *audioBridge) handleProxyAudio(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	seekMs, _ := strconv.ParseInt(q.Get("seek_ms"), 10, 64)
	if seekMs < 0 {
		seekMs = 0
	}
	filePath := q.Get("file")
	trackID := q.Get("track")

	apiBase, _, token, dataDir := b.local.BridgeInfo()
	var inputArg string
	if filePath != "" {
		// Restrict filePath strictly to <dataDir>/cache/remote.
		cacheDir := filepath.Clean(filepath.Join(dataDir, "cache", "remote"))
		clean := filepath.Clean(filePath)
		if !strings.HasPrefix(clean, cacheDir+string(filepath.Separator)) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if seekMs == 0 {
			if r.Method == http.MethodHead {
				http.ServeFile(w, r, clean)
				return
			}
			b.metricSet("active_streams", float64(b.activeStreams.Add(1)), nil, "Active audio proxy streams.")
			defer func() {
				b.metricSet("active_streams", float64(b.activeStreams.Add(-1)), nil, "Active audio proxy streams.")
			}()
			cw := &countingResponseWriter{ResponseWriter: w}
			start := time.Now()
			http.ServeFile(cw, r, clean)
			if cw.status >= 400 {
				b.recordPlaybackError("proxy_cache")
			} else {
				b.recordStreamTransfer("cache", cw.bytes, time.Since(start))
			}
			return
		}
		inputArg = clean
	} else if trackID != "" {
		upstream := fmt.Sprintf("%s/v1/media/tracks/%s/audio?token=%s",
			strings.TrimRight(apiBase, "/"), url.PathEscape(trackID), url.QueryEscape(token))
		if seekMs == 0 {
			req, err := http.NewRequestWithContext(r.Context(), r.Method, upstream, nil)
			if err != nil {
				b.recordPlaybackError("proxy_upstream")
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			if rng := r.Header.Get("Range"); rng != "" {
				req.Header.Set("Range", rng)
			}
			resp, err := b.client.Do(req)
			if err != nil {
				b.recordPlaybackError("proxy_upstream")
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 400 {
				b.recordPlaybackError("proxy_upstream")
			}
			for _, hk := range []string{"Content-Type", "Content-Length", "Accept-Ranges", "Content-Range"} {
				if v := resp.Header.Get(hk); v != "" {
					w.Header().Set(hk, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			if r.Method != http.MethodHead {
				b.metricSet("active_streams", float64(b.activeStreams.Add(1)), nil, "Active audio proxy streams.")
				defer func() {
					b.metricSet("active_streams", float64(b.activeStreams.Add(-1)), nil, "Active audio proxy streams.")
				}()
				start := time.Now()
				n, copyErr := io.Copy(w, resp.Body)
				if copyErr != nil && r.Context().Err() == nil {
					b.recordPlaybackError("proxy_upstream")
				}
				if resp.StatusCode < 400 {
					b.recordStreamTransfer("upstream", n, time.Since(start))
				}
			}
			return
		}
		inputArg = upstream
	} else {
		http.NotFound(w, r)
		return
	}

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "audio/wav")
		w.WriteHeader(http.StatusOK)
		return
	}
	sec := fmt.Sprintf("%.3f", float64(seekMs)/1000.0)
	cmd := exec.CommandContext(r.Context(), "ffmpeg",
		"-hide_banner", "-nostdin", "-loglevel", "error",
		"-ss", sec, "-i", inputArg, "-vn",
		"-f", "wav", "pipe:1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		b.recordPlaybackError("ffmpeg")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := cmd.Start(); err != nil {
		b.recordPlaybackError("ffmpeg")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	b.metricSet("active_streams", float64(b.activeStreams.Add(1)), nil, "Active audio proxy streams.")
	defer func() {
		b.metricSet("active_streams", float64(b.activeStreams.Add(-1)), nil, "Active audio proxy streams.")
	}()
	start := time.Now()
	w.Header().Set("Content-Type", "audio/wav")
	w.WriteHeader(http.StatusOK)
	n, copyErr := io.Copy(w, stdout)
	waitErr := cmd.Wait()
	if (copyErr != nil || waitErr != nil) && r.Context().Err() == nil {
		b.recordPlaybackError("ffmpeg")
	}
	b.recordStreamTransfer("ffmpeg_seek", n, time.Since(start))
}

func (b *audioBridge) LoadTarget(configTarget, dataDir string) {
	dev := strings.TrimSpace(configTarget)
	if dev == "" && dataDir != "" {
		if raw, err := os.ReadFile(filepath.Join(dataDir, "target-device")); err == nil {
			dev = strings.TrimSpace(string(raw))
		}
	}
	b.mu.Lock()
	b.targetDevice = dev
	b.mu.Unlock()
}

func (b *audioBridge) TargetDevice() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.targetDevice
}

func (b *audioBridge) SetTargetDevice(dev string) {
	dev = strings.TrimSpace(dev)
	b.mu.Lock()
	b.targetDevice = dev
	b.lastTrackID = ""
	b.lastStatus = ""
	b.playingOnSpeaker = false
	b.canSeek = false
	b.duckedBySpeaker = false
	b.ignoreBeforeAtMs = 0
	b.lastVol = -1
	b.cancelEndTimerLocked()
	b.mu.Unlock()
	_, _, _, dataDir := b.local.BridgeInfo()
	if dataDir != "" {
		_ = os.MkdirAll(dataDir, 0o755)
		_ = os.WriteFile(filepath.Join(dataDir, "target-device"), []byte(dev+"\n"), 0o644)
	}
}

type bridgeSnapshot struct {
	Connected    bool
	TargetDevice string
	StreamBase   string
	Current      PlayerState
	LastError    string
}

func (b *audioBridge) Snapshot() bridgeSnapshot {
	_, streamBase, _, _ := b.local.BridgeInfo()
	b.mu.Lock()
	defer b.mu.Unlock()
	return bridgeSnapshot{
		Connected:    b.connected,
		TargetDevice: b.targetDevice,
		StreamBase:   streamBase,
		Current:      b.current,
		LastError:    b.lastErr,
	}
}

// Run keeps the local audio proxy and SSE connection to nikgobd alive until ctx is cancelled.
func (b *audioBridge) Run(ctx context.Context) {
	b.startProxy(ctx)
	for {
		if ctx.Err() != nil {
			return
		}
		apiBase, _, token, _ := b.local.BridgeInfo()
		if token == "" || !b.local.Status().Running {
			b.setConnected(false, "")
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}
		err := b.consumeSSE(ctx, apiBase, token)
		b.setConnected(false, "")
		if err != nil && ctx.Err() == nil {
			b.recordPlaybackError("sse")
			b.logf("debug", "nikgob bridge SSE: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (b *audioBridge) setConnected(on bool, errMsg string) {
	b.mu.Lock()
	b.connected = on
	if errMsg != "" {
		b.lastErr = errMsg
	}
	b.mu.Unlock()
}

func (b *audioBridge) consumeSSE(ctx context.Context, apiBase, token string) error {
	endpoint := apiBase + "/v1/events?token=" + url.QueryEscape(token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("SSE HTTP %d", resp.StatusCode)
	}
	b.setConnected(true, "")

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 16<<10), 1<<20)
	var eventName string
	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 {
			eventName = ""
			return
		}
		if eventName == "" || eventName == "state" {
			var ps PlayerState
			if json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &ps) == nil {
				b.applyState(ctx, ps, apiBase, token)
			}
		}
		eventName = ""
		dataLines = dataLines[:0]
	}

	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "event:"); ok {
			eventName = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimSpace(v))
		}
	}
	flush()
	return sc.Err()
}

func (b *audioBridge) postNikgob(ctx context.Context, apiBase, token, path string, payload any) bool {
	if apiBase == "" || token == "" {
		return false
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			b.recordPlaybackError("control")
			return false
		}
		body = bytes.NewReader(raw)
	}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodPost, strings.TrimRight(apiBase, "/")+path, body)
	if err != nil {
		b.recordPlaybackError("control")
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			b.recordPlaybackError("control")
		}
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b.recordPlaybackError("control")
		return false
	}
	return true
}

func (b *audioBridge) probeAudio(ctx context.Context, audioURL string) bool {
	start := time.Now()
	defer func() {
		b.metricObserve("track_probe_duration_seconds", time.Since(start).Seconds(),
			map[string]string{"kind": "upstream"}, "Duration of track availability probes in seconds.", timingBuckets)
	}()
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodHead, audioURL, nil)
	if err != nil {
		return false
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// findMatchingCacheFile locates the cached audio file in <dataDir>/cache/remote/
// that matches the given track by .meta hash or embedded ffprobe tags (title/artist).
func (b *audioBridge) findMatchingCacheFile(ctx context.Context, dataDir string, track *NowTrack, durationMs int64) string {
	if dataDir == "" || track == nil {
		return ""
	}
	if track.ID != "" {
		b.mu.Lock()
		cached := b.trackFileCache[track.ID]
		b.mu.Unlock()
		if cached != "" {
			if fi, err := os.Stat(cached); err == nil && !fi.IsDir() && fi.Size() >= 1024 {
				return cached
			}
		}
	}

	cacheDir := filepath.Join(dataDir, "cache", "remote")
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return ""
	}

	// Fast path: if nikgobd still has <trackID>.meta with the blake3 hash, match directly.
	if track.ID != "" {
		if raw, err := os.ReadFile(filepath.Join(cacheDir, track.ID+".meta")); err == nil {
			hash := strings.TrimSpace(string(raw))
			if len(hash) == 64 {
				for _, e := range entries {
					if !e.IsDir() && strings.HasPrefix(e.Name(), hash+".") && !strings.HasSuffix(e.Name(), ".part") {
						p := filepath.Join(cacheDir, e.Name())
						b.rememberTrackFile(track.ID, p)
						return p
					}
				}
			}
		}
	}

	wantTitle := normTag(track.Title)
	if wantTitle == "" {
		return ""
	}
	var wantArtists []string
	for _, a := range track.Artists {
		if na := normTag(a); na != "" {
			wantArtists = append(wantArtists, na)
		}
	}

	var bestPath string
	bestScore := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".part") || strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".meta") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() < 1024 {
			continue
		}
		fullPath := filepath.Join(cacheDir, name)
		meta := b.probeFileMeta(ctx, fullPath)
		score := scoreAudioMeta(meta, wantTitle, wantArtists, durationMs)
		if score > bestScore {
			bestScore = score
			bestPath = fullPath
		}
	}
	if bestPath != "" && track.ID != "" {
		b.rememberTrackFile(track.ID, bestPath)
	}
	return bestPath
}

func (b *audioBridge) rememberTrackFile(trackID, path string) {
	b.mu.Lock()
	b.trackFileCache[trackID] = path
	b.mu.Unlock()
}

func (b *audioBridge) probeFileMeta(ctx context.Context, path string) audioMeta {
	b.mu.Lock()
	if m, ok := b.metaCache[path]; ok {
		b.mu.Unlock()
		return m
	}
	b.mu.Unlock()

	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pctx, "ffprobe",
		"-v", "quiet",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		path,
	).Output()
	if err != nil {
		return audioMeta{}
	}
	var parsed struct {
		Format struct {
			Duration string            `json:"duration"`
			Tags     map[string]string `json:"tags"`
		} `json:"format"`
		Streams []struct {
			Duration string            `json:"duration"`
			Tags     map[string]string `json:"tags"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return audioMeta{}
	}
	var m audioMeta
	readTags := func(tags map[string]string) {
		for k, v := range tags {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			switch strings.ToLower(k) {
			case "title":
				if m.Title == "" {
					m.Title = v
				}
			case "artist", "album_artist":
				if m.Artist == "" {
					m.Artist = v
				}
			}
		}
	}
	readTags(parsed.Format.Tags)
	for _, s := range parsed.Streams {
		readTags(s.Tags)
	}
	durStr := parsed.Format.Duration
	if durStr == "" && len(parsed.Streams) > 0 {
		durStr = parsed.Streams[0].Duration
	}
	if sec, err := strconv.ParseFloat(durStr, 64); err == nil && sec > 0 {
		m.DurationMs = int64(math.Round(sec * 1000))
	}
	b.mu.Lock()
	b.metaCache[path] = m
	b.mu.Unlock()
	return m
}

func normTag(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

func scoreAudioMeta(m audioMeta, wantTitle string, wantArtists []string, wantDurMs int64) int {
	gotTitle := normTag(m.Title)
	if gotTitle == "" {
		return 0
	}
	score := 0
	switch {
	case gotTitle == wantTitle:
		score += 100
	case strings.Contains(gotTitle, wantTitle) || strings.Contains(wantTitle, gotTitle):
		score += 60
	default:
		return 0
	}
	gotArtist := normTag(m.Artist)
	if gotArtist != "" {
		for _, a := range wantArtists {
			if gotArtist == a || strings.Contains(gotArtist, a) || strings.Contains(a, gotArtist) {
				score += 40
				break
			}
		}
	}
	if wantDurMs > 0 && m.DurationMs > 0 {
		diff := m.DurationMs - wantDurMs
		if diff < 0 {
			diff = -diff
		}
		if diff <= 2500 {
			score += 20
		}
	}
	return score
}

func (b *audioBridge) cancelEndTimerLocked() {
	b.playGen++
	if b.endTimer != nil {
		b.endTimer.Stop()
		b.endTimer = nil
	}
}

// armEndTimerLocked schedules a POST /v1/player/next call when the current
// track finishes. nikgobd runs with NIKGOB_NO_AUDIO=1 (NullPlayback), which
// does not emit TrackEnded events on its own.
func (b *audioBridge) armEndTimerLocked(ctx context.Context, trackID string, durMs, posMs int64, rate float64, apiBase, token string) {
	b.cancelEndTimerLocked()
	if trackID == "" || durMs <= 0 || apiBase == "" || token == "" {
		return
	}
	if rate <= 0 {
		rate = 1.0
	}
	remMs := float64(durMs-posMs)/rate + 600
	if remMs < 200 {
		remMs = 200
	}
	gen := b.playGen
	b.endTimer = time.AfterFunc(time.Duration(remMs)*time.Millisecond, func() {
		b.mu.Lock()
		ok := b.playGen == gen && b.current.Status == "playing" && b.lastTrackID == trackID && !b.duckedBySpeaker
		b.mu.Unlock()
		if !ok || ctx.Err() != nil {
			return
		}
		b.postNikgob(ctx, apiBase, token, "/v1/player/next", nil)
	})
}

// OnSpeakerState pauses nikgobd while the target speaker is listening,
// thinking, or speaking (e.g. during marusya-ask announcements or voice turns),
// and resumes once the speaker returns to idle.
func (b *audioBridge) OnSpeakerState(ctx context.Context, device, state string) {
	b.mu.Lock()
	target := b.targetDevice
	if target != "" && device != "" && target != device {
		b.mu.Unlock()
		return
	}
	apiBase, token := b.apiBase, b.apiToken
	if apiBase == "" || token == "" {
		b.mu.Unlock()
		apiBase, _, token, _ = b.local.BridgeInfo()
		b.mu.Lock()
	}
	switch {
	case state != "idle" && state != "":
		if b.current.Status == "playing" && !b.duckedBySpeaker {
			b.duckedBySpeaker = true
			b.cancelEndTimerLocked()
			b.mu.Unlock()
			b.postNikgob(ctx, apiBase, token, "/v1/player/pause", nil)
			return
		}
	case state == "idle":
		if b.duckedBySpeaker {
			b.duckedBySpeaker = false
			b.mu.Unlock()
			b.postNikgob(ctx, apiBase, token, "/v1/player/resume", nil)
			return
		}
	}
	b.mu.Unlock()
}

func (b *audioBridge) applyState(ctx context.Context, ps PlayerState, apiBase, token string) {
	b.mu.Lock()
	b.apiBase = apiBase
	b.apiToken = token
	prevTrack := b.lastTrackID
	prevStatus := b.lastStatus
	prevPosMs := b.lastPosMs
	prevAtMs := b.lastAtMs
	prevRate := b.lastRate
	prevVol := b.lastVol
	wasPlaying := b.playingOnSpeaker
	canSeek := b.canSeek
	ignoreBefore := b.ignoreBeforeAtMs
	hadState := b.hasState
	target := b.targetDevice
	proxyBase := b.proxyBase

	trackID := ""
	if ps.Track != nil {
		trackID = ps.Track.ID
	}
	// Skip stale SSE events buffered while startTrack paused/seeked/resumed nikgobd,
	// unless the user switched to a different track or stopped playback.
	if ignoreBefore > 0 && ps.AtMs > 0 && ps.AtMs <= ignoreBefore && trackID == prevTrack && ps.Status != "stopped" {
		b.mu.Unlock()
		return
	}

	vol := int(math.Round(math.Max(0, math.Min(1, ps.Volume)) * 100))
	if ps.Muted {
		vol = 0
	}

	// Detect explicit user seek on the same playing track.
	seeked := false
	if hadState && wasPlaying && canSeek && prevStatus == "playing" && ps.Status == "playing" &&
		trackID != "" && trackID == prevTrack && prevRate > 0 && prevAtMs > 0 && ps.AtMs >= prevAtMs &&
		ps.PositionMs != prevPosMs {
		expected := float64(prevPosMs) + float64(ps.AtMs-prevAtMs)*prevRate
		if math.Abs(float64(ps.PositionMs)-expected) > seekJumpMs {
			seeked = true
		}
	}

	b.current = ps
	b.hasState = true
	b.lastTrackID = trackID
	b.lastStatus = ps.Status
	b.lastPosMs = ps.PositionMs
	b.lastAtMs = ps.AtMs
	b.lastRate = ps.Rate
	b.lastVol = vol
	b.mu.Unlock()

	runCmd := func(action string, args map[string]any) bool {
		cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		if _, err := b.cmd.Command(cctx, target, action, args); err != nil {
			b.recordPlaybackError("speaker_cmd")
			b.logf("warn", "nikgob bridge %s: %v", action, err)
			b.mu.Lock()
			b.lastErr = err.Error()
			b.mu.Unlock()
			return false
		}
		b.mu.Lock()
		b.lastErr = ""
		b.mu.Unlock()
		return true
	}

	startTrack := func(seekMs int64) {
		trackStart := time.Now()
		b.mu.Lock()
		b.cancelEndTimerLocked()
		if trackID != prevTrack {
			b.duckedBySpeaker = false
		}
		b.mu.Unlock()
		if wasPlaying && (trackID != prevTrack || seeked) {
			runCmd("media.control", map[string]any{"operation": "stop"})
		}
		// Pause nikgobd while the speaker buffers/loads the track so the app
		// timer does not run ahead during yt-dlp or Mesh transfer.
		pausedNikgob := b.postNikgob(ctx, apiBase, token, "/v1/player/pause", nil)

		_, _, _, dataDir := b.local.BridgeInfo()
		upstream := fmt.Sprintf("%s/v1/media/tracks/%s/audio?token=%s",
			strings.TrimRight(apiBase, "/"), url.PathEscape(trackID), url.QueryEscape(token))
		var ok bool
		var source string
		seekable := true
		startedPosMs := seekMs
		durMs := ps.DurationMs
		if b.probeAudio(ctx, upstream) {
			source = "upstream"
			playURL := upstream
			if proxyBase != "" && seekMs > 0 {
				playURL = fmt.Sprintf("%s/audio/track.wav?track=%s&seek_ms=%d",
					proxyBase, url.QueryEscape(trackID), seekMs)
			}
			ok = runCmd("media.play_url", map[string]any{"url": playURL})
		} else if proxyBase != "" {
			// In Sound-only mode, nikgobd pulls the track into cache/remote/ over Mesh.
			cacheStart := time.Now()
			cacheFile := b.findMatchingCacheFile(ctx, dataDir, ps.Track, ps.DurationMs)
			if cacheFile == "" {
				for i := 0; i < 25 && cacheFile == ""; i++ {
					select {
					case <-ctx.Done():
						return
					case <-time.After(100 * time.Millisecond):
						cacheFile = b.findMatchingCacheFile(ctx, dataDir, ps.Track, ps.DurationMs)
					}
				}
			}
			b.metricObserve("track_probe_duration_seconds", time.Since(cacheStart).Seconds(),
				map[string]string{"kind": "cache"}, "Duration of track availability probes in seconds.", timingBuckets)
			if cacheFile != "" {
				source = "cache"
				if durMs <= 0 {
					if m := b.probeFileMeta(ctx, cacheFile); m.DurationMs > 0 {
						durMs = m.DurationMs
					}
				}
				ext := filepath.Ext(cacheFile)
				if ext == "" || seekMs > 0 {
					ext = ".wav"
				}
				playURL := fmt.Sprintf("%s/audio/track%s?file=%s&seek_ms=%d",
					proxyBase, ext, url.QueryEscape(cacheFile), seekMs)
				ok = runCmd("media.play_url", map[string]any{"url": playURL})
			} else if ps.Track != nil && strings.TrimSpace(ps.Track.Title) != "" {
				source = "search"
				seekable = false
				startedPosMs = 0
				q := strings.TrimSpace(strings.Join(ps.Track.Artists, " ") + " " + ps.Track.Title)
				ok = runCmd("media.play_search", map[string]any{"query": q})
			}
		} else if ps.Track != nil && strings.TrimSpace(ps.Track.Title) != "" {
			source = "search"
			seekable = false
			startedPosMs = 0
			q := strings.TrimSpace(strings.Join(ps.Track.Artists, " ") + " " + ps.Track.Title)
			ok = runCmd("media.play_search", map[string]any{"query": q})
		} else {
			source = "upstream"
			ok = runCmd("media.play_url", map[string]any{"url": upstream})
		}

		if source != "" {
			b.metricObserve("track_start_duration_seconds", time.Since(trackStart).Seconds(),
				map[string]string{"source": source}, "Time from track event to speaker playback start in seconds.", timingBuckets)
			if ok {
				b.metricInc("tracks_started_total", 1, map[string]string{"source": source}, "Tracks started on the speaker by source.")
			}
		}

		if pausedNikgob && ok {
			b.postNikgob(ctx, apiBase, token, "/v1/player/seek", map[string]any{"position_ms": startedPosMs})
			b.postNikgob(ctx, apiBase, token, "/v1/player/resume", nil)
		}

		nowMs := time.Now().UnixMilli()
		b.mu.Lock()
		b.playingOnSpeaker = ok
		b.canSeek = ok && seekable
		if ok {
			b.current.Status = "playing"
			b.currentDurMs = durMs
			b.lastStatus = "playing"
			b.lastPosMs = startedPosMs
			b.lastAtMs = nowMs
			b.lastRate = 1.0
			if pausedNikgob {
				b.ignoreBeforeAtMs = nowMs + 350
			}
			b.armEndTimerLocked(ctx, trackID, durMs, startedPosMs, ps.Rate, apiBase, token)
		}
		b.mu.Unlock()
	}

	switch ps.Status {
	case "playing":
		needStart := trackID != "" && (!wasPlaying || trackID != prevTrack || prevStatus == "" || prevStatus == "stopped" || prevStatus == "buffering" || seeked)
		if needStart {
			startTrack(ps.PositionMs)
		} else if prevStatus == "paused" && trackID == prevTrack && trackID != "" && wasPlaying {
			if !runCmd("media.control", map[string]any{"operation": "play"}) {
				startTrack(ps.PositionMs)
			} else {
				b.mu.Lock()
				durMs := ps.DurationMs
				if durMs <= 0 {
					durMs = b.currentDurMs
				}
				b.armEndTimerLocked(ctx, trackID, durMs, ps.PositionMs, ps.Rate, apiBase, token)
				b.mu.Unlock()
			}
		}
	case "buffering":
		b.mu.Lock()
		b.cancelEndTimerLocked()
		b.mu.Unlock()
		if wasPlaying {
			runCmd("media.control", map[string]any{"operation": "stop"})
			b.mu.Lock()
			b.playingOnSpeaker = false
			b.mu.Unlock()
		}
	case "paused":
		b.mu.Lock()
		b.cancelEndTimerLocked()
		b.mu.Unlock()
		if prevStatus == "playing" && wasPlaying {
			if !runCmd("media.control", map[string]any{"operation": "pause"}) {
				b.mu.Lock()
				b.playingOnSpeaker = false
				b.mu.Unlock()
			}
		}
	case "stopped":
		if (prevStatus == "playing" || prevStatus == "paused") && wasPlaying {
			runCmd("media.control", map[string]any{"operation": "stop"})
		}
		b.mu.Lock()
		b.cancelEndTimerLocked()
		b.playingOnSpeaker = false
		b.canSeek = false
		b.duckedBySpeaker = false
		b.mu.Unlock()
	}

	if hadState && vol != prevVol && (ps.Status == "playing" || ps.Status == "paused") {
		runCmd("volume.set", map[string]any{"level": vol})
	}
}

// detectLANIP returns the preferred non-loopback IPv4 address of the host so
// speakers on the LAN can stream directly from nikgobd's /v1/media/ endpoint.
func detectLANIP() string {
	conn, err := net.DialTimeout("udp4", "1.1.1.1:80", time.Second)
	if err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil && !addr.IP.IsLoopback() {
			return addr.IP.String()
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP.To4()
			if ip != nil && ip.IsPrivate() && !ip.IsLoopback() {
				return ip.String()
			}
		}
	}
	return ""
}
