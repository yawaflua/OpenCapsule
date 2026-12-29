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

// Package exec implements a [wakeword.Detector] backed by an external
// keyword-spotting process.
//
// The process receives raw microphone PCM (LINEAR16, 16 kHz, mono) on stdin
// and must print one line to stdout for every detection, e.g. the detected
// keyword. JSON lines of the form {"event":"detection",...} are accepted
// too (other events such as ready/score heartbeats are ignored), which
// matches spotters like the capsule kws binary. This makes any engine
// usable — openWakeWord, Porcupine, Vosk, microWakeWord or a vendor binary
// — without linking it into the agent.
package exec

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	osexec "os/exec"
	"strings"
	"sync"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/wakeword"
)

const defaultReadyGrace = 1500 * time.Millisecond

// Detector runs an external keyword spotter.
type Detector struct {
	// Command is the program and its arguments.
	Command []string
	// Dir is the working directory for the process; optional.
	Dir string
	// Env appends extra KEY=VALUE pairs to the inherited environment.
	Env []string
	// Source labels emitted detections (default "exec").
	Source string
	// Cooldown suppresses repeated detections of the same utterance.
	Cooldown time.Duration
	// ReadyGrace is how long a running process without an explicit JSON
	// "ready" event must stay alive before OnState(true, "") fires.
	// Zero uses defaultReadyGrace.
	ReadyGrace time.Duration
	// OnState, when set, is called when the spotter becomes ready (active=true)
	// or exits/fails (active=false, errMsg=last stderr line or exit error).
	OnState func(active bool, errMsg string)
	Logger  *slog.Logger
}

var _ wakeword.Detector = (*Detector)(nil)

// WantsAudio implements [wakeword.Detector].
func (d *Detector) WantsAudio() bool { return true }

// Run implements [wakeword.Detector]. The process is restarted if it exits.
func (d *Detector) Run(ctx context.Context, audio <-chan []byte, out chan<- wakeword.Detection) error {
	if len(d.Command) == 0 {
		return fmt.Errorf("wakeword/exec: empty command")
	}
	log := d.Logger
	if log == nil {
		log = slog.Default()
	}
	for {
		err := d.runOnce(ctx, audio, out)
		if ctx.Err() != nil {
			return nil
		}
		log.Error("wake word process exited, restarting", "cmd", d.Command[0], "err", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

func (d *Detector) runOnce(ctx context.Context, audio <-chan []byte, out chan<- wakeword.Detection) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := osexec.CommandContext(runCtx, d.Command[0], d.Command[1:]...)
	if d.Dir != "" {
		cmd.Dir = d.Dir
	}
	if len(d.Env) > 0 {
		cmd.Env = append(os.Environ(), d.Env...)
	}
	tail := &lastLineWriter{dst: os.Stderr}
	cmd.Stderr = tail
	stdin, err := cmd.StdinPipe()
	if err != nil {
		d.reportState(false, err.Error())
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		d.reportState(false, err.Error())
		return err
	}
	if err := cmd.Start(); err != nil {
		d.reportState(false, err.Error())
		return err
	}

	var readyOnce sync.Once
	markReady := func() {
		readyOnce.Do(func() {
			if runCtx.Err() == nil {
				d.reportState(true, "")
			}
		})
	}
	grace := d.ReadyGrace
	if grace <= 0 {
		grace = defaultReadyGrace
	}
	readyTimer := time.AfterFunc(grace, markReady)
	defer readyTimer.Stop()

	go feed(runCtx, stdin, audio)

	source := d.Source
	if source == "" {
		source = "exec"
	}

	var last time.Time
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if isReadyEvent(line) {
			readyTimer.Stop()
			markReady()
			continue
		}
		kw, ok := parseDetection(line)
		if !ok {
			continue
		}
		readyTimer.Stop()
		markReady()
		now := time.Now()
		if now.Sub(last) < d.Cooldown {
			continue
		}
		last = now
		select {
		case out <- wakeword.Detection{Source: source, Keyword: kw, At: now}:
		default:
		}
	}
	readyTimer.Stop()
	cancel()
	waitErr := cmd.Wait()
	if ctx.Err() == nil {
		msg := tail.Last()
		if msg == "" && waitErr != nil {
			msg = waitErr.Error()
		}
		if msg == "" {
			msg = "процесс распознавания ключевого слова завершился"
		}
		d.reportState(false, msg)
	}
	return waitErr
}

func (d *Detector) reportState(active bool, errMsg string) {
	if d.OnState != nil {
		d.OnState(active, errMsg)
	}
}

func isReadyEvent(line string) bool {
	if len(line) == 0 || line[0] != '{' {
		return false
	}
	var evt struct {
		Event string `json:"event"`
	}
	return json.Unmarshal([]byte(line), &evt) == nil && evt.Event == "ready"
}

// parseDetection converts one stdout line from the spotter process into a
// keyword. A plain line is the keyword itself. A JSON line counts only
// when its event is "detection" (ready/score heartbeats are ignored); an
// explicit "keyword" field wins, otherwise the keyword is "kws".
func parseDetection(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", false
	}
	if line[0] != '{' {
		return line, true
	}
	var evt struct {
		Event   string `json:"event"`
		Keyword string `json:"keyword"`
	}
	if json.Unmarshal([]byte(line), &evt) != nil || evt.Event != "detection" {
		return "", false
	}
	if evt.Keyword == "" {
		evt.Keyword = "kws"
	}
	return evt.Keyword, true
}

func feed(ctx context.Context, w io.WriteCloser, audio <-chan []byte) {
	defer w.Close()
	for {
		select {
		case <-ctx.Done():
			return
		case f, ok := <-audio:
			if !ok {
				return
			}
			if _, err := w.Write(f); err != nil {
				return
			}
		}
	}
}

// lastLineWriter forwards writes to dst while remembering the last non-empty
// line (truncated to 512 bytes) for surfacing startup errors.
type lastLineWriter struct {
	dst  io.Writer
	mu   sync.Mutex
	buf  bytes.Buffer
	last string
}

func (w *lastLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	for _, b := range p {
		if b == '\n' {
			if s := strings.TrimSpace(w.buf.String()); s != "" {
				w.last = truncateLine(s, 512)
			}
			w.buf.Reset()
		} else if w.buf.Len() < 1024 {
			w.buf.WriteByte(b)
		}
	}
	w.mu.Unlock()
	if w.dst != nil {
		return w.dst.Write(p)
	}
	return len(p), nil
}

func (w *lastLineWriter) Last() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := strings.TrimSpace(w.buf.String()); s != "" {
		return truncateLine(s, 512)
	}
	return w.last
}

func truncateLine(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
