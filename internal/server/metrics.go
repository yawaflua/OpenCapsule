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

package server

import (
	"crypto/subtle"
	"net/http"

	"github.com/yawaflua/marusya-gemini/internal/metrics"
)

// Metrics returns the server's Prometheus metrics registry.
func (s *Server) Metrics() *metrics.Registry { return s.metrics }

// handleMetrics serves GET /metrics in Prometheus text exposition format 0.0.4
// when metrics are enabled in settings. An optional Bearer token may be set in
// Settings.MetricsToken; when empty, scrapes are allowed without auth on LAN.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	st := s.Settings()
	if !st.MetricsEnabled {
		http.Error(w, "metrics disabled", http.StatusNotFound)
		return
	}
	if st.MetricsToken != "" {
		if subtle.ConstantTimeCompare([]byte(bearerToken(r)), []byte(st.MetricsToken)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.metrics.WritePrometheus(w)
}
