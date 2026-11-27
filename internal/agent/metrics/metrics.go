// Package metrics serves the agent's Prometheus metrics in the text exposition
// format without the client_golang library, which is too heavy for the agent's
// footprint budget (PLAN §3.9, depguard). It exposes a fixed, small set of
// runtime gauges; add new ones here deliberately.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"time"
)

// Info labels the bp_agent_info metric.
type Info struct {
	Mode    string
	Version string
	Fleet   string
	Site    string
	Cluster string
	Node    string
}

// Collector produces the agent's metrics.
type Collector struct {
	info  Info
	start time.Time
	// rss returns resident memory in bytes; replaceable in tests.
	rss func() (uint64, bool)
	// cpu returns total user+system CPU seconds used by the process.
	cpu func() (float64, bool)
}

// New returns a collector for an agent started now.
func New(info Info) *Collector {
	return &Collector{info: info, start: time.Now(), rss: readRSS, cpu: readCPU}
}

// ServeHTTP writes all metrics in Prometheus text format.
func (c *Collector) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_ = c.Write(w) // a failed write means the scraper went away; nothing to do
}

// Write emits all metrics to w.
func (c *Collector) Write(w io.Writer) error {
	samples := []metrics.Sample{
		{Name: "/sched/goroutines:goroutines"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	metrics.Read(samples)

	b := &strings.Builder{}
	gauge(b, "bp_agent_info", "Agent build and identity.",
		fmt.Sprintf(`{mode=%q,version=%q,go=%q,fleet=%q,site=%q,cluster=%q,node=%q}`,
			c.info.Mode, c.info.Version, runtime.Version(), c.info.Fleet, c.info.Site, c.info.Cluster, c.info.Node), 1)
	gauge(b, "bp_agent_uptime_seconds", "Seconds since the agent started.", "", time.Since(c.start).Seconds())
	gauge(b, "go_goroutines", "Number of goroutines.", "", float64(samples[0].Value.Uint64()))
	gauge(b, "go_heap_objects_bytes", "Bytes of live and unswept heap objects.", "", float64(samples[1].Value.Uint64()))
	gauge(b, "go_memory_total_bytes", "All memory mapped by the Go runtime.", "", float64(samples[2].Value.Uint64()))
	counter(b, "go_gc_cycles_total", "Completed GC cycles.", float64(samples[3].Value.Uint64()))
	if rss, ok := c.rss(); ok {
		gauge(b, "process_resident_memory_bytes", "Resident memory size in bytes (budget: 50 MiB).", "", float64(rss))
	}
	if cpu, ok := c.cpu(); ok {
		counter(b, "process_cpu_seconds_total", "Total user and system CPU time in seconds.", cpu)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func gauge(b *strings.Builder, name, help, labels string, v float64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n%s%s %s\n", name, help, name, name, labels, strconv.FormatFloat(v, 'g', -1, 64))
}

func counter(b *strings.Builder, name, help string, v float64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s counter\n%s %s\n", name, help, name, name, strconv.FormatFloat(v, 'g', -1, 64))
}

// readRSS reads resident memory from /proc/self/statm (Linux). On other
// platforms the metric is simply omitted.
func readRSS() (uint64, bool) {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	ps := os.Getpagesize()
	if ps <= 0 {
		return 0, false
	}
	return parseStatm(string(data), uint64(ps))
}

func parseStatm(s string, pageSize uint64) (uint64, bool) {
	f := strings.Fields(s)
	if len(f) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseUint(f[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return pages * pageSize, true
}

// readCPU reads utime+stime from /proc/self/stat (Linux, in clock ticks of 1/100 s).
func readCPU() (float64, bool) {
	data, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return 0, false
	}
	return parseStat(string(data))
}

// clockTicks is USER_HZ, 100 on every Linux architecture Blueprint targets.
const clockTicks = 100

func parseStat(s string) (float64, bool) {
	// Field 2 (comm) may contain spaces; parse after the closing ')'.
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(s[i+1:])
	// After comm: state(3) ... utime is field 14, stime field 15 => indexes 11, 12 here.
	if len(f) < 13 {
		return 0, false
	}
	ut, err1 := strconv.ParseUint(f[11], 10, 64)
	st, err2 := strconv.ParseUint(f[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return float64(ut+st) / clockTicks, true
}
