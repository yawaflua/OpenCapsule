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

package exec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/wakeword"
)

func TestSwitchableStateReporting(t *testing.T) {
	dir := t.TempDir()
	readyScript := filepath.Join(dir, "ready.sh")
	if err := os.WriteFile(readyScript, []byte("#!/bin/sh\necho '{\"event\":\"ready\"}'\ncat >/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	failScript := filepath.Join(dir, "fail.sh")
	if err := os.WriteFile(failScript, []byte("#!/bin/sh\necho 'kws: не найден model.bin' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	type stateEvt struct {
		active bool
		source string
		errMsg string
	}
	evCh := make(chan stateEvt, 16)

	sw := NewSwitchable(0, nil)
	sw.ReadyGrace = 50 * time.Millisecond
	sw.OnState = func(active bool, source, errMsg string) {
		evCh <- stateEvt{active: active, source: source, errMsg: errMsg}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	audio := make(chan []byte, 4)
	out := make(chan wakeword.Detection, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = sw.Run(ctx, audio, out)
	}()

	waitFor := func(pred func(stateEvt) bool, desc string) stateEvt {
		t.Helper()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for {
			select {
			case ev := <-evCh:
				if pred(ev) {
					return ev
				}
			case <-timer.C:
				t.Fatalf("timeout waiting for %s", desc)
			}
		}
	}

	sw.SetSpec(Spec{Command: []string{readyScript}, Dir: dir, Source: "plugin:kws", Version: "1"})
	waitFor(func(e stateEvt) bool { return e.active && e.source == "plugin:kws" && e.errMsg == "" }, "ready active")

	sw.SetSpec(Spec{Command: []string{failScript}, Dir: dir, Source: "plugin:kws", Version: "2"})
	ev := waitFor(func(e stateEvt) bool { return !e.active && strings.Contains(e.errMsg, "не найден model.bin") }, "stderr failure")
	if ev.source != "plugin:kws" {
		t.Fatalf("source = %q, want plugin:kws", ev.source)
	}

	sw.SetSpec(Spec{})
	waitFor(func(e stateEvt) bool { return !e.active && e.source == "" && e.errMsg == "" }, "cleared state")

	cancel()
	<-done
}
