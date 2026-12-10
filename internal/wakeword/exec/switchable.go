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
// are simply dropped by the unresolved tap buffer.
type Switchable struct {
	// Cooldown suppresses repeated detections of the same utterance.
	Cooldown time.Duration
	Logger   *slog.Logger

	mu      sync.Mutex
	cmd     []string
	changed chan struct{}
}

var _ wakeword.Detector = (*Switchable)(nil)

// NewSwitchable returns a Switchable with no command set (spotter off).
func NewSwitchable(cooldown time.Duration, logger *slog.Logger) *Switchable {
	return &Switchable{Cooldown: cooldown, Logger: logger, changed: make(chan struct{}, 1)}
}

// Set replaces the spotter command; nil or empty stops the spotter. It is
// safe to call concurrently with Run, and re-setting the command that is
// already running is a no-op.
func (s *Switchable) Set(cmd []string) {
	s.mu.Lock()
	s.cmd = append([]string(nil), cmd...)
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

func (s *Switchable) current() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmd...)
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
		cmd := s.current()
		if len(cmd) == 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-changed:
				continue
			}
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
				break wait
			case <-changed:
				if slices.Equal(s.current(), cmd) {
					continue wait // same spotter re-applied: keep it running
				}
				cancel()
				<-errCh
				break wait
			}
		}
		cancel()
	}
}
