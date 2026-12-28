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

package sysstats

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func writeFake(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHardware(t *testing.T) {
	root := t.TempDir()
	writeFake(t, root, "proc/device-tree/model", []byte("VK Capsula Mini\x00"))
	writeFake(t, root, "proc/device-tree/compatible", []byte("vk,capsula-mini\x00amlogic,a113d\x00amlogic,meson-axg\x00"))
	writeFake(t, root, "proc/sys/kernel/osrelease", []byte("6.18.0-alpine\n"))

	c := &Collector{Root: root}
	hw := c.Hardware()
	if hw.Model != "VK Capsula Mini" || hw.Board != "vk,capsula-mini" || hw.SoC != "amlogic,a113d" || hw.Kernel != "6.18.0-alpine" || hw.Arch == "" {
		t.Fatalf("Hardware() = %+v", hw)
	}
}

func TestSample(t *testing.T) {
	root := t.TempDir()
	writeFake(t, root, "proc/stat", []byte("cpu  100 0 100 800 0 0 0 0 0 0\n"))
	writeFake(t, root, "proc/loadavg", []byte("0.42 0.30 0.25 1/80 1234\n"))
	writeFake(t, root, "proc/meminfo", []byte("MemTotal:       262144 kB\nMemFree:         50000 kB\nMemAvailable:   131072 kB\n"))
	writeFake(t, root, "proc/self/status", []byte("Name:\tmarusya-agent\nVmRSS:\t   12345 kB\n"))
	writeFake(t, root, "proc/uptime", []byte("3600.50 14000.00\n"))
	writeFake(t, root, "sys/class/thermal/thermal_zone0/temp", []byte("47500\n"))
	writeFake(t, root, "proc/net/wireless", []byte("Inter-| sta-|   Quality        |   Discarded packets               | Missed | WE\n face | tus | link level noise |  nwid  crypt   frag  retry   misc | beacon | 22\n wlan0: 0000   58.  -52.  -256        0      0      0      0      0        0\n"))

	c := &Collector{Root: root, TmpfsPath: root}
	first := c.Sample()
	if first.CPUPercent != 0 {
		t.Fatalf("first CPU sample = %v, want 0 (baseline)", first.CPUPercent)
	}
	if first.MemTotalBytes != 262144*1024 || first.MemAvailBytes != 131072*1024 {
		t.Fatalf("mem = %d / %d", first.MemAvailBytes, first.MemTotalBytes)
	}
	if first.AgentRSSBytes != 12345*1024 {
		t.Fatalf("rss = %d", first.AgentRSSBytes)
	}
	if !first.HasTemp || math.Abs(first.TempC-47.5) > 0.01 {
		t.Fatalf("temp = %v (%v)", first.TempC, first.HasTemp)
	}
	if !first.HasWifi || first.WifiRSSIDBm != -52 {
		t.Fatalf("wifi = %d (%v)", first.WifiRSSIDBm, first.HasWifi)
	}
	if math.Abs(first.Load1-0.42) > 0.001 || math.Abs(first.UptimeSec-3600.5) > 0.01 {
		t.Fatalf("load=%v uptime=%v", first.Load1, first.UptimeSec)
	}
	if first.TmpfsTotalBytes == 0 {
		t.Fatal("expected non-zero statfs total")
	}

	// Second sample: +50 busy, +50 idle => 50% CPU.
	writeFake(t, root, "proc/stat", []byte("cpu  125 0 125 850 0 0 0 0 0 0\n"))
	second := c.Sample()
	if math.Abs(second.CPUPercent-50.0) > 0.1 {
		t.Fatalf("second CPU sample = %v, want 50", second.CPUPercent)
	}
}
