// Package metrics keeps counters, gauges and latency histograms and writes
// them in the Prometheus text exposition format.
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Registry holds every metric of the process.
type Registry struct {
	mu     sync.Mutex
	order  []string
	help   map[string]string
	typ    map[string]string
	series map[string]map[string]series // name -> labels -> series
	gauges map[string]func() float64
}

type series interface {
	write(w io.Writer, name, labels string)
}

// New returns an empty registry.
func New() *Registry {
	return &Registry{help: map[string]string{}, typ: map[string]string{}, series: map[string]map[string]series{}, gauges: map[string]func() float64{}}
}

func (r *Registry) declare(name, typ, help string) {
	if _, ok := r.typ[name]; !ok {
		r.order = append(r.order, name)
		r.typ[name], r.help[name] = typ, help
		r.series[name] = map[string]series{}
	}
}

type counter struct{ v atomic.Uint64 }

func (c *counter) write(w io.Writer, name, labels string) {
	fmt.Fprintf(w, "%s%s %d\n", name, labels, c.v.Load())
}

// Labels renders label pairs: Labels("a", "1", "b", "2") -> {a="1",b="2"}.
func Labels(kv ...string) string {
	if len(kv) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(kv[i])
		b.WriteString(`="`)
		b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(kv[i+1]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

// Inc adds n to a counter.
func (r *Registry) Inc(name, help string, n uint64, kv ...string) {
	labels := Labels(kv...)
	r.mu.Lock()
	r.declare(name, "counter", help)
	s, ok := r.series[name][labels]
	if !ok {
		s = &counter{}
		r.series[name][labels] = s
	}
	r.mu.Unlock()
	s.(*counter).v.Add(n)
}

var buckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type histogram struct {
	mu     sync.Mutex
	counts [15]uint64
	sum    float64
	n      uint64
}

func (h *histogram) write(w io.Writer, name, labels string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	inner := strings.TrimSuffix(strings.TrimPrefix(labels, "{"), "}")
	sep := ""
	if inner != "" {
		sep = ","
	}
	var cum uint64
	for i, b := range buckets {
		cum += h.counts[i]
		fmt.Fprintf(w, "%s_bucket{%s%sle=\"%g\"} %d\n", name, inner, sep, b, cum)
	}
	fmt.Fprintf(w, "%s_bucket{%s%sle=\"+Inf\"} %d\n", name, inner, sep, h.n)
	fmt.Fprintf(w, "%s_sum%s %g\n%s_count%s %d\n", name, labels, h.sum, name, labels, h.n)
}

// Observe records a duration in a histogram.
func (r *Registry) Observe(name, help string, d time.Duration, kv ...string) {
	labels := Labels(kv...)
	r.mu.Lock()
	r.declare(name, "histogram", help)
	s, ok := r.series[name][labels]
	if !ok {
		s = &histogram{}
		r.series[name][labels] = s
	}
	r.mu.Unlock()
	h := s.(*histogram)
	v := d.Seconds()
	i := sort.SearchFloat64s(buckets, v)
	h.mu.Lock()
	if i < len(buckets) {
		h.counts[i]++
	}
	h.sum += v
	h.n++
	h.mu.Unlock()
}

// Gauge registers a value read when metrics are written.
func (r *Registry) Gauge(name, help string, f func() float64) {
	r.mu.Lock()
	r.declare(name, "gauge", help)
	r.gauges[name] = f
	r.mu.Unlock()
}

// Write writes every metric.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	names := append([]string(nil), r.order...)
	r.mu.Unlock()
	for _, name := range names {
		r.mu.Lock()
		typ, help := r.typ[name], r.help[name]
		g := r.gauges[name]
		keys := make([]string, 0, len(r.series[name]))
		for k := range r.series[name] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		ss := make([]series, len(keys))
		for i, k := range keys {
			ss[i] = r.series[name][k]
		}
		r.mu.Unlock()
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
		if g != nil {
			v := g()
			if math.IsNaN(v) {
				v = 0
			}
			fmt.Fprintf(w, "%s %g\n", name, v)
		}
		for i, s := range ss {
			s.write(w, name, keys[i])
		}
	}
}
