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

// Package sysstats reads speaker hardware metadata and lightweight resource
// usage directly from /proc, /sys and statfs without spawning subprocesses.
// Designed for constrained embedded Linux speakers (256 MB RAM, Cortex-A53/A35).
package sysstats

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/yawaflua/marusya-gemini/internal/models"
)

// Collector samples CPU, memory, tmpfs, thermal and Wi-Fi metrics from a
// Linux sysroot (normally "/"). It is safe for concurrent use.
type Collector struct {
	Root      string
	TmpfsPath string

	mu        sync.Mutex
	hasCPU    bool
	prevTotal uint64
	prevIdle  uint64
}

// New creates a [Collector] reading from the host's root filesystem.
func New() *Collector {
	return &Collector{Root: "/", TmpfsPath: "/tmp"}
}

func (c *Collector) root() string {
	if c.Root == "" {
		return "/"
	}
	return c.Root
}

func (c *Collector) path(rel string) string {
	return filepath.Join(c.root(), rel)
}

// Hardware detects static board, SoC, architecture and kernel metadata once.
func (c *Collector) Hardware() *models.HardwareInfo {
	hw := &models.HardwareInfo{
		Arch: runtime.GOARCH,
	}
	if b, err := os.ReadFile(c.path("proc/device-tree/model")); err == nil {
		hw.Model = cleanDTString(b)
	}
	if b, err := os.ReadFile(c.path("proc/device-tree/compatible")); err == nil {
		parts := splitDTCompatible(b)
		if len(parts) > 0 {
			hw.Board = parts[0]
		}
		if len(parts) > 1 {
			hw.SoC = parts[1]
		}
	}
	if b, err := os.ReadFile(c.path("proc/sys/kernel/osrelease")); err == nil {
		hw.Kernel = strings.TrimSpace(string(b))
	}
	if hw.Model == "" && hw.Board != "" {
		hw.Model = hw.Board
	}
	return hw
}

// Sample reads one lightweight snapshot of system resources.
func (c *Collector) Sample() models.DeviceStats {
	var st models.DeviceStats

	if total, idle, ok := readCPUStat(c.path("proc/stat")); ok {
		c.mu.Lock()
		if c.hasCPU && total > c.prevTotal {
			dt := total - c.prevTotal
			di := uint64(0)
			if idle > c.prevIdle {
				di = idle - c.prevIdle
			}
			if di <= dt {
				st.CPUPercent = float64(dt-di) * 100.0 / float64(dt)
			}
		}
		c.prevTotal, c.prevIdle, c.hasCPU = total, idle, true
		c.mu.Unlock()
	}

	st.Load1 = readLoad1(c.path("proc/loadavg"))
	st.MemTotalBytes, st.MemAvailBytes = readMemInfo(c.path("proc/meminfo"))
	st.AgentRSSBytes = readSelfRSS(c.path("proc/self/status"))
	st.UptimeSec = readUptime(c.path("proc/uptime"))

	tmpfs := c.TmpfsPath
	if tmpfs == "" {
		tmpfs = "/tmp"
	}
	st.TmpfsTotalBytes, st.TmpfsUsedBytes = readStatfs(tmpfs)

	if temp, ok := readThermal(c.path("sys/class/thermal")); ok {
		st.TempC = temp
		st.HasTemp = true
	}
	if rssi, ok := readWifiRSSI(c.path("proc/net/wireless")); ok {
		st.WifiRSSIDBm = rssi
		st.HasWifi = true
	}
	return st
}

func cleanDTString(b []byte) string {
	b = bytes.TrimRight(b, "\x00\r\n ")
	return strings.TrimSpace(string(b))
}

func splitDTCompatible(b []byte) []string {
	var out []string
	for _, part := range bytes.Split(b, []byte{0}) {
		s := strings.TrimSpace(string(part))
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func readCPUStat(path string) (total, idle uint64, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0, 0, false
	}
	fields := strings.Fields(sc.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	var vals []uint64
	for _, s := range fields[1:] {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		total += v
		vals = append(vals, v)
	}
	// idle = fields[4] (index 3) + iowait = fields[5] (index 4) when present.
	idle = vals[3]
	if len(vals) > 4 {
		idle += vals[4]
	}
	return total, idle, true
}

func readLoad1(path string) float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(fields[0], 64)
	return v
}

func readMemInfo(path string) (total, avail uint64) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	var memFree, buffers, cached uint64
	var hasAvail bool
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "MemTotal":
			total = kb * 1024
		case "MemAvailable":
			avail = kb * 1024
			hasAvail = true
		case "MemFree":
			memFree = kb * 1024
		case "Buffers":
			buffers = kb * 1024
		case "Cached":
			cached = kb * 1024
		}
	}
	if !hasAvail && total > 0 {
		avail = memFree + buffers + cached
	}
	return total, avail
}

func readSelfRSS(path string) uint64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "VmRSS:"))
		if len(fields) == 0 {
			return 0
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0
		}
		return kb * 1024
	}
	return 0
}

func readUptime(path string) float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(fields[0], 64)
	return v
}

func readStatfs(path string) (total, used uint64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	bsize := uint64(st.Bsize)
	total = st.Blocks * bsize
	free := st.Bfree * bsize
	if total >= free {
		used = total - free
	}
	return total, used
}

func readThermal(dir string) (float64, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, false
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "thermal_zone") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name(), "temp"))
		if err != nil {
			continue
		}
		raw, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
		if err != nil {
			continue
		}
		// Linux thermal sysfs normally reports millidegrees Celsius; some
		// older vendor kernels report whole degrees directly.
		if raw > 200 || raw < -200 {
			raw /= 1000.0
		}
		if raw > -40 && raw < 150 {
			return raw, true
		}
	}
	return 0, false
}

func readWifiRSSI(path string) (int, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	// Skip the two header lines of /proc/net/wireless.
	for range 2 {
		if !sc.Scan() {
			return 0, false
		}
	}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		_, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		// Fields: status link level noise ...
		if len(fields) < 3 {
			continue
		}
		lvl := strings.TrimSuffix(fields[2], ".")
		v, err := strconv.Atoi(lvl)
		if err != nil {
			continue
		}
		// Some drivers report unsigned 0..255 where dBm = v - 256.
		if v > 0 && v <= 255 {
			v -= 256
		}
		return v, true
	}
	return 0, false
}
