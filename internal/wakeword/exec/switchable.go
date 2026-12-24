// Copyright 2026 The Marusya-Gemini Authors.
// SPDX-License-Identifier: Apache-2.0

package exec

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/wakeword"
)

// Switchable is a [wakeword.Detector] whose external spotter command can
// be swapped at runtime with [Switchable.Set] — including to nothing,
// which stops the spotter. It always wants audio so the [wakeword.Multi]
// fan-out keeps a tap open for it; while no command is set the frames
// are drained and discarded so they do not pile up in the tap buffer.
type Switchable struct {
	// Cooldown suppresses repeated detections of the same utterance.
	Cooldown time.Duration
	Logger   *slog.Logger

	mu      sync.Mutex
	cmd     []string
	version string
	changed chan struct{}
}

var _ wakeword.Detector = (*Switchable)(nil)

// NewSwitchable returns a Switchable with no command set (spotter off).
func NewSwitchable(cooldown time.Duration, logger *slog.Logger) *Switchable {
	return &Switchable{Cooldown: cooldown, Logger: logger, changed: make(chan struct{}, 1)}
}

// Set replaces the spotter command; nil or empty stops the spotter. version
// identifies the underlying binary/model revision: changing either cmd or
// version restarts the running process, while re-applying the same cmd and
// version is a no-op. Safe to call concurrently with Run.
func (s *Switchable) Set(cmd []string, version string) {
	s.mu.Lock()
	s.cmd = append([]string(nil), cmd...)
	s.version = version
	if s.changed == nil {
		s.changed = make(chan struct{}, 1)
	}
	ch := s.changed
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Switchable) current() ([]string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmd...), s.version
}

// WantsAudio implements [wakeword.Detector].
func (s *Switchable) WantsAudio() bool { return true }

// Run implements [wakeword.Detector]. It blocks until ctx is done.
func (s *Switchable) Run(ctx context.Context, audio <-chan []byte, out chan<- wakeword.Detection) error {
	s.mu.Lock()
	if s.changed == nil {
		s.changed = make(chan struct{}, 1)
	}
	changed := s.changed
	s.mu.Unlock()

	for {
		cmd, version := s.current()
		if len(cmd) == 0 {
			select {
			case <-ctx.Done():
				return nil
			case _, ok := <-audio:
				if !ok {
					audio = nil
				}
			case <-changed:
			}
			continue
		}

		inner := &Detector{Command: cmd, Cooldown: s.Cooldown, Logger: s.Logger}
		ictx, cancel := context.WithCancel(ctx)
		errCh := make(chan error, 1)
		go func() { errCh <- inner.Run(ictx, audio, out) }()

	wait:
		for {
			select {
			case <-ctx.Done():
				cancel()
				<-errCh
				return nil
			case err := <-errCh:
				cancel()
				if s.Logger != nil && err != nil {
					s.Logger.Error("switchable wake word detector exited, restarting", "cmd", cmd[0], "err", err)
				}
				// Back off briefly before restarting if inner.Run ever exits
				// without ctx cancellation.
				t := time.NewTimer(2 * time.Second)
				select {
				case <-ctx.Done():
					t.Stop()
					return nil
				case <-changed:
					t.Stop()
				case <-t.C:
				}
				break wait
			case <-changed:
				nextCmd, nextVer := s.current()
				if slices.Equal(nextCmd, cmd) && nextVer == version {
					continue wait // same spotter and revision: keep it running
				}
				cancel()
				<-errCh
				break wait
			}
		}
		cancel()
	}
}
