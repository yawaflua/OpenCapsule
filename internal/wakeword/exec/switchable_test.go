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
	script := "#!/bin/sh\nwhile true; do echo hit; sleep 0.15; done\n"
	path := filepath.Join(t.TempDir(), "fake-spotter")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	sw := NewSwitchable(0, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	audio := make(chan []byte)
	out := make(chan wakeword.Detection, 16)
	done := make(chan error, 1)
	go func() { done <- sw.Run(ctx, audio, out) }()

	// Off: no detections.
	select {
	case d := <-out:
		t.Fatalf("detection while disabled: %+v", d)
	case <-time.After(400 * time.Millisecond):
	}

	// On: detections flow.
	sw.Set([]string{path})
	deadline := time.After(3 * time.Second)
	count := 0
	for count == 0 {
		select {
		case <-out:
			count++
		case <-deadline:
			t.Fatal("no detections after Set")
		}
	}

	// Re-setting the same command keeps the spotter running.
	sw.Set([]string{path})
	select {
	case <-out:
	case <-time.After(2 * time.Second):
		t.Fatal("spotter stopped by redundant Set")
	}

	// Off again: detections stop.
	sw.Set(nil)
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
	case <-time.After(500 * time.Millisecond):
	}

	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}
