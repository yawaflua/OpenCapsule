// Copyright 2026 The Marusya-Gemini Authors.
// SPDX-License-Identifier: Apache-2.0

package exec

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/wakeword"
)

func TestSwitchable(t *testing.T) {
	// Print our PID on every line so the test can tell whether the process
	// was kept alive or restarted.
	script := "#!/bin/sh\nwhile true; do echo \"pid=$$\"; sleep 0.1; done\n"
	path := filepath.Join(t.TempDir(), "fake-spotter")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	sw := NewSwitchable(0, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	audio := make(chan []byte, 4)
	out := make(chan wakeword.Detection, 16)
	done := make(chan error, 1)
	go func() { done <- sw.Run(ctx, audio, out) }()

	// Off: audio frames are drained and no detections arrive.
	audio <- []byte{1, 2, 3, 4}
	select {
	case d := <-out:
		t.Fatalf("detection while disabled: %+v", d)
	case <-time.After(300 * time.Millisecond):
	}
	if n := len(audio); n != 0 {
		t.Errorf("audio buffer len while off = %d, want 0 (drained)", n)
	}

	readDet := func() wakeword.Detection {
		t.Helper()
		select {
		case d := <-out:
			return d
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for detection")
			return wakeword.Detection{}
		}
	}

	// On: detections flow.
	sw.Set([]string{path}, "v1")
	first := readDet()

	// Re-setting the same command and version keeps the same process running.
	sw.Set([]string{path}, "v1")
	second := readDet()
	if second.Keyword != first.Keyword {
		t.Errorf("redundant Set restarted spotter: %q -> %q", first.Keyword, second.Keyword)
	}

	// Changing the version restarts the process even with the exact same command.
	sw.Set([]string{path}, "v2")
	deadline := time.After(3 * time.Second)
	restarted := false
	for !restarted {
		select {
		case d := <-out:
			if d.Keyword != first.Keyword {
				restarted = true
			}
		case <-deadline:
			t.Fatalf("version change did not restart spotter (still %q)", first.Keyword)
		}
	}

	// Off again: detections stop.
	sw.Set(nil, "")
	time.Sleep(200 * time.Millisecond) // let an in-flight detection land
	for {
		select {
		case <-out:
		default:
			goto drained
		}
	}
drained:
	select {
	case d := <-out:
		t.Fatalf("detection after Set(nil): %+v", d)
	case <-time.After(400 * time.Millisecond):
	}

	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}
