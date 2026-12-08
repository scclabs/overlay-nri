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
// overlay-nri daemon and renders them in Prometheus 0.0.4 text format.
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

// PrometheusContentType is the Content-Type of AppendPrometheus output.
const PrometheusContentType = "text/plain; version=0.0.4; charset=utf-8"

// AppendPrometheus appends all metrics in Prometheus text exposition format
// (version 0.0.4) to dst. With a sufficiently large dst (about 2 KiB) it
// performs zero heap allocations. A nil receiver appends nothing.
func (m *Metrics) AppendPrometheus(dst []byte) []byte {
	if m == nil {
		return dst
	}
	b := append(dst, "# HELP overlay_nri_build_info Build information for overlay-nri.\n"+
		"# TYPE overlay_nri_build_info gauge\n"+
		`overlay_nri_build_info{version="`...)
	b = append(b, m.version...)
	b = append(b, "\"} 1\n"+
		"# HELP overlay_nri_connected Whether the NRI plugin is connected to containerd (1=connected, 0=disconnected).\n"+
		"# TYPE overlay_nri_connected gauge\n"+
		"overlay_nri_connected "...)
	b = strconv.AppendInt(b, m.connected.Load(), 10)
	b = append(b, "\n# HELP overlay_nri_reconnects_total Total number of NRI reconnect attempts.\n"+
		"# TYPE overlay_nri_reconnects_total counter\n"+
		"overlay_nri_reconnects_total "...)
	b = strconv.AppendUint(b, m.reconnects.Load(), 10)
	b = append(b, "\n# HELP overlay_nri_create_container_total Total number of CreateContainer calls by result.\n"+
		"# TYPE overlay_nri_create_container_total counter\n"+
		`overlay_nri_create_container_total{result="injected"} `...)
	b = strconv.AppendUint(b, m.injected.Load(), 10)
	b = append(b, "\n"+`overlay_nri_create_container_total{result="passthrough"} `...)
	b = strconv.AppendUint(b, m.passthrough.Load(), 10)
	b = append(b, "\n"+`overlay_nri_create_container_total{result="rejected"} `...)
	b = strconv.AppendUint(b, m.rejected.Load(), 10)
	b = append(b, "\n# HELP overlay_nri_create_container_duration_seconds Duration of CreateContainer handling in seconds.\n"+
		"# TYPE overlay_nri_create_container_duration_seconds histogram\n"...)
	var cum uint64
	for i := range durationBuckets {
		cum += m.durBuckets[i].Load()
		b = append(b, `overlay_nri_create_container_duration_seconds_bucket{le="`...)
		b = append(b, durationBucketLabels[i]...)
		b = append(b, `"} `...)
		b = strconv.AppendUint(b, cum, 10)
		b = append(b, '\n')
	}
	cum += m.durBuckets[len(durationBuckets)].Load()
	b = append(b, `overlay_nri_create_container_duration_seconds_bucket{le="+Inf"} `...)
	b = strconv.AppendUint(b, cum, 10)
	b = append(b, "\noverlay_nri_create_container_duration_seconds_sum "...)
	b = strconv.AppendFloat(b, float64(m.durSumNanos.Load())/float64(time.Second), 'g', -1, 64)
	b = append(b, "\noverlay_nri_create_container_duration_seconds_count "...)
	b = strconv.AppendUint(b, cum, 10)
	return append(b, '\n')
}
