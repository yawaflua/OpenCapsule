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

func TestParseDetection(t *testing.T) {
	tests := []struct {
		line string
		kw   string
		ok   bool
	}{
		{"", "", false},
		{"маруся", "маруся", true},
		{"  anton  ", "anton", true},
		{`{"event":"ready"}`, "", false},
		{`{"event":"score","score":0.42}`, "", false},
		{`{"event":"detection","score":0.997}`, "kws", true},
		{`{"event":"detection","keyword":"маруся","score":0.997}`, "маруся", true},
		{`{not json`, "", false},
		{`{"event":"other"}`, "", false},
	}
	for _, tc := range tests {
		kw, ok := parseDetection(tc.line)
		if kw != tc.kw || ok != tc.ok {
			t.Errorf("parseDetection(%q) = %q, %v; want %q, %v", tc.line, kw, ok, tc.kw, tc.ok)
		}
	}
}

// The spotter process speaks JSON lines (ready heartbeat, score spam, one
// detection); only the detection must surface, exactly once.
func TestRunJSONSpotter(t *testing.T) {
	script := "#!/bin/sh\n" +
		"printf '%s\\n' '{\"event\":\"ready\"}' '{\"event\":\"score\",\"score\":0.5}' " +
		"'{\"event\":\"detection\",\"score\":0.997,\"keyword\":\"маруся\"}'\n" +
		"cat >/dev/null\n"
	path := filepath.Join(t.TempDir(), "fake-spotter")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := &Detector{Command: []string{path}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	audio := make(chan []byte)
	out := make(chan wakeword.Detection, 4)
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx, audio, out) }()

	select {
	case det := <-out:
		if det.Source != "exec" || det.Keyword != "маруся" {
			t.Errorf("detection = %+v; want source=exec keyword=маруся", det)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no detection from JSON spotter")
	}

	select {
	case det := <-out:
		t.Errorf("unexpected extra detection %+v (ready/score must be ignored)", det)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}
