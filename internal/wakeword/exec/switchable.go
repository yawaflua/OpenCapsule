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

// Spec describes the spotter process managed by a [Switchable].
type Spec struct {
	Command []string
	Dir     string
	Env     []string
	Source  string
	Version string
}

func (a Spec) equal(b Spec) bool {
	return a.Dir == b.Dir &&
		a.Source == b.Source &&
		a.Version == b.Version &&
		slices.Equal(a.Command, b.Command) &&
		slices.Equal(a.Env, b.Env)
}

func (a Spec) clone() Spec {
	return Spec{
		Command: append([]string(nil), a.Command...),
		Dir:     a.Dir,
		Env:     append([]string(nil), a.Env...),
		Source:  a.Source,
		Version: a.Version,
	}
}

// Switchable is a [wakeword.Detector] whose external spotter command can
// be swapped at runtime with [Switchable.Set] or [Switchable.SetSpec] —
// including to nothing, which stops the spotter. It always wants audio so
// the [wakeword.Multi] fan-out keeps a tap open for it; while no command is
// set the frames are drained and discarded so they do not pile up in the tap
// buffer.
type Switchable struct {
	// Cooldown suppresses repeated detections of the same utterance.
	Cooldown time.Duration
	// ReadyGrace overrides [Detector.ReadyGrace] when positive.
	ReadyGrace time.Duration
	// OnState, when set, is notified whenever the spotter becomes active,
	// stops, or fails on startup.
	OnState func(active bool, source, errMsg string)
	Logger  *slog.Logger

	mu      sync.Mutex
	spec    Spec
	changed chan struct{}

	stateMu     sync.Mutex
	active      bool
	stateSource string
	stateErr    string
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
	source := ""
	if len(cmd) > 0 {
		source = "kws"
	}
	s.SetSpec(Spec{Command: cmd, Version: version, Source: source})
}

// SetSpec replaces the spotter process specification; an empty Command stops
// the spotter. Safe to call concurrently with Run.
func (s *Switchable) SetSpec(spec Spec) {
	s.mu.Lock()
	s.spec = spec.clone()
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

// State returns the latest reported spotter readiness state.
func (s *Switchable) State() (active bool, source, errMsg string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.active, s.stateSource, s.stateErr
}

func (s *Switchable) emitState(active bool, source, errMsg string) {
	s.stateMu.Lock()
	changed := s.active != active || s.stateSource != source || s.stateErr != errMsg
	s.active, s.stateSource, s.stateErr = active, source, errMsg
	cb := s.OnState
	s.stateMu.Unlock()
	if changed && cb != nil {
		cb(active, source, errMsg)
	}
}

func (s *Switchable) current() Spec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spec.clone()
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
		spec := s.current()
		if len(spec.Command) == 0 {
			s.emitState(false, "", "")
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

		source := spec.Source
		if source == "" {
			source = "exec"
		}
		inner := &Detector{
			Command:    spec.Command,
			Dir:        spec.Dir,
			Env:        spec.Env,
			Source:     source,
			Cooldown:   s.Cooldown,
			ReadyGrace: s.ReadyGrace,
			Logger:     s.Logger,
			OnState: func(active bool, errMsg string) {
				s.emitState(active, source, errMsg)
			},
		}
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
					s.Logger.Error("switchable wake word detector exited, restarting", "cmd", spec.Command[0], "err", err)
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
				next := s.current()
				if next.equal(spec) {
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
