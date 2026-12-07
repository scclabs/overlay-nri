/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package overlay

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// MetricResultInjected indicates CreateContainer injected the OCI overlay hook.
	MetricResultInjected = "injected"
	// MetricResultPassthrough indicates CreateContainer ignored a non-opted-in container.
	MetricResultPassthrough = "passthrough"
	// MetricResultRejected indicates CreateContainer rejected an opted-in container due to validation or policy.
	MetricResultRejected = "rejected"
)

var durationBuckets = [...]float64{
	0.0001, 0.0005, 0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5,
}

var durationBucketLabels = [len(durationBuckets)]string{
	"0.0001", "0.0005", "0.001", "0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5",
}

var promLabelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// Metrics records lock-free Prometheus counters, gauges, and histograms for the
// overlay-nri daemon and exposes them over HTTP in Prometheus 0.0.4 text format.
// All methods are nil-safe on a *Metrics receiver.
type Metrics struct {
	version     string
	connected   atomic.Int64
	reconnects  atomic.Uint64
	injected    atomic.Uint64
	passthrough atomic.Uint64
	rejected    atomic.Uint64
	durBuckets  [len(durationBuckets) + 1]atomic.Uint64
	durSumNanos atomic.Uint64
}

// NewMetrics constructs a Metrics collector tagged with build version.
func NewMetrics(version string) *Metrics {
	return &Metrics{
		version: promLabelEscaper.Replace(version),
	}
}

// SetConnected updates the overlay_nri_connected gauge (1 when connected, 0 otherwise).
func (m *Metrics) SetConnected(connected bool) {
	if m == nil {
		return
	}
	if connected {
		m.connected.Store(1)
	} else {
		m.connected.Store(0)
	}
}

// IncReconnect increments the overlay_nri_reconnects_total counter.
func (m *Metrics) IncReconnect() {
	if m == nil {
		return
	}
	m.reconnects.Add(1)
}

// ObserveCreateContainer records the outcome ("injected", "passthrough", or
// "rejected") and duration of one CreateContainer call.
func (m *Metrics) ObserveCreateContainer(result string, d time.Duration) {
	if m == nil {
		return
	}
	switch result {
	case MetricResultInjected:
		m.injected.Add(1)
	case MetricResultPassthrough:
		m.passthrough.Add(1)
	case MetricResultRejected:
		m.rejected.Add(1)
	}
	if d < 0 {
		d = 0
	}
	secs := d.Seconds()
	idx := len(durationBuckets)
	for i, le := range durationBuckets {
		if secs <= le {
			idx = i
			break
		}
	}
	m.durBuckets[idx].Add(1)
	m.durSumNanos.Add(uint64(d))
}

// ServeHTTP writes metrics in Prometheus text exposition format (version 0.0.4).
func (m *Metrics) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if w == nil {
		return
	}
	if m == nil {
		http.Error(w, "metrics disabled", http.StatusServiceUnavailable)
		return
	}
	if r != nil && r.Method != "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var sb strings.Builder
	sb.Grow(1536)

	sb.WriteString("# HELP overlay_nri_build_info Build information for overlay-nri.\n")
	sb.WriteString("# TYPE overlay_nri_build_info gauge\n")
	sb.WriteString(`overlay_nri_build_info{version="`)
	sb.WriteString(m.version)
	sb.WriteString("\"} 1\n")

	sb.WriteString("# HELP overlay_nri_connected Whether the NRI plugin is connected to containerd (1=connected, 0=disconnected).\n")
	sb.WriteString("# TYPE overlay_nri_connected gauge\n")
	sb.WriteString("overlay_nri_connected ")
	sb.WriteString(strconv.FormatInt(m.connected.Load(), 10))
	sb.WriteByte('\n')

	sb.WriteString("# HELP overlay_nri_reconnects_total Total number of NRI reconnect attempts.\n")
	sb.WriteString("# TYPE overlay_nri_reconnects_total counter\n")
	sb.WriteString("overlay_nri_reconnects_total ")
	sb.WriteString(strconv.FormatUint(m.reconnects.Load(), 10))
	sb.WriteByte('\n')

	sb.WriteString("# HELP overlay_nri_create_container_total Total number of CreateContainer calls by result.\n")
	sb.WriteString("# TYPE overlay_nri_create_container_total counter\n")
	sb.WriteString(`overlay_nri_create_container_total{result="injected"} `)
	sb.WriteString(strconv.FormatUint(m.injected.Load(), 10))
	sb.WriteByte('\n')
	sb.WriteString(`overlay_nri_create_container_total{result="passthrough"} `)
	sb.WriteString(strconv.FormatUint(m.passthrough.Load(), 10))
	sb.WriteByte('\n')
	sb.WriteString(`overlay_nri_create_container_total{result="rejected"} `)
	sb.WriteString(strconv.FormatUint(m.rejected.Load(), 10))
	sb.WriteByte('\n')

	var counts [len(durationBuckets) + 1]uint64
	for i := range counts {
		counts[i] = m.durBuckets[i].Load()
	}
	sumSecs := float64(m.durSumNanos.Load()) / float64(time.Second)

	sb.WriteString("# HELP overlay_nri_create_container_duration_seconds Duration of CreateContainer handling in seconds.\n")
	sb.WriteString("# TYPE overlay_nri_create_container_duration_seconds histogram\n")
	var cum uint64
	for i := range durationBuckets {
		cum += counts[i]
		sb.WriteString(`overlay_nri_create_container_duration_seconds_bucket{le="`)
		sb.WriteString(durationBucketLabels[i])
		sb.WriteString(`"} `)
		sb.WriteString(strconv.FormatUint(cum, 10))
		sb.WriteByte('\n')
	}
	cum += counts[len(durationBuckets)]
	sb.WriteString(`overlay_nri_create_container_duration_seconds_bucket{le="+Inf"} `)
	sb.WriteString(strconv.FormatUint(cum, 10))
	sb.WriteByte('\n')
	sb.WriteString("overlay_nri_create_container_duration_seconds_sum ")
	sb.WriteString(strconv.FormatFloat(sumSecs, 'g', -1, 64))
	sb.WriteByte('\n')
	sb.WriteString("overlay_nri_create_container_duration_seconds_count ")
	sb.WriteString(strconv.FormatUint(cum, 10))
	sb.WriteByte('\n')

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r == nil || r.Method != http.MethodHead {
		_, _ = io.WriteString(w, sb.String())
	}
}
