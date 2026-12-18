// Package metrics is a small Prometheus-compatible metrics registry. It
// covers counters, gauges and histograms with labels, which is all the
// platform needs, without pulling in the full client library and its
// dependency tree.
package metrics

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Registry holds metric families and writes them in the Prometheus text
// format.
type Registry struct {
	mu       sync.Mutex
	families []family
}

type family interface {
	name() string
	write(b *strings.Builder)
}

// printf appends to the output buffer; writes to a strings.Builder cannot fail.
func printf(b *strings.Builder, format string, args ...any) {
	_, _ = fmt.Fprintf(b, format, args...)
}

// New returns an empty registry.
func New() *Registry { return &Registry{} }

func (r *Registry) add(f family) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.families {
		if existing.name() == f.name() {
			panic("metrics: duplicate metric " + f.name())
		}
	}
	r.families = append(r.families, f)
}

// Handler serves the registry on /metrics.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		r.mu.Lock()
		fams := append([]family(nil), r.families...)
		r.mu.Unlock()
		sort.Slice(fams, func(i, j int) bool { return fams[i].name() < fams[j].name() })
		var b strings.Builder
		for _, f := range fams {
			f.write(&b)
		}
		_, _ = io.WriteString(w, b.String())
	})
}

// labelled stores one value per combination of label values.
type labelled struct {
	mu     sync.Mutex
	labels []string
	values map[string]*float64
}

func newLabelled(labels []string) labelled {
	return labelled{labels: labels, values: map[string]*float64{}}
}

func (l *labelled) key(values []string) string {
	if len(values) != len(l.labels) {
		panic(fmt.Sprintf("metrics: want %d label values, got %d", len(l.labels), len(values)))
	}
	return strings.Join(values, "\xff")
}

func (l *labelled) render(values string, extra ...string) string {
	parts := strings.Split(values, "\xff")
	var b strings.Builder
	n := 0
	write := func(k, v string) {
		if n > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(escape(v))
		b.WriteByte('"')
		n++
	}
	for i, k := range l.labels {
		write(k, parts[i])
	}
	for i := 0; i+1 < len(extra); i += 2 {
		write(extra[i], extra[i+1])
	}
	if n == 0 {
		return ""
	}
	return "{" + b.String() + "}"
}

func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`).Replace(s)
}

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// Counter --------------------------------------------------------------

// Counter only goes up.
type Counter struct {
	n, help string
	labelled
}

// NewCounter registers a counter.
func (r *Registry) NewCounter(name, help string, labels ...string) *Counter {
	c := &Counter{n: name, help: help, labelled: newLabelled(labels)}
	r.add(c)
	return c
}

func (c *Counter) name() string { return c.n }

// Add increases the counter for the given label values.
func (c *Counter) Add(v float64, labelValues ...string) {
	if v < 0 {
		panic("metrics: counter cannot decrease")
	}
	k := c.key(labelValues)
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.values[k]
	if !ok {
		p = new(float64)
		c.values[k] = p
	}
	*p += v
}

// Inc adds one.
func (c *Counter) Inc(labelValues ...string) { c.Add(1, labelValues...) }

func (c *Counter) write(b *strings.Builder) {
	c.mu.Lock()
	defer c.mu.Unlock()
	printf(b, "# HELP %s %s\n# TYPE %s counter\n", c.n, c.help, c.n)
	for _, k := range sortedKeys(c.values) {
		printf(b, "%s%s %s\n", c.n, c.render(k), formatFloat(*c.values[k]))
	}
}

// Gauge ----------------------------------------------------------------

// Gauge can go up and down.
type Gauge struct {
	n, help string
	labelled
}

// NewGauge registers a gauge.
func (r *Registry) NewGauge(name, help string, labels ...string) *Gauge {
	g := &Gauge{n: name, help: help, labelled: newLabelled(labels)}
	r.add(g)
	return g
}

func (g *Gauge) name() string { return g.n }

// Set sets the gauge for the given label values.
func (g *Gauge) Set(v float64, labelValues ...string) {
	k := g.key(labelValues)
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.values[k]
	if !ok {
		p = new(float64)
		g.values[k] = p
	}
	*p = v
}

// Replace swaps in a complete new set of values at once, so a scrape never
// sees the gauge half rebuilt. fill is called with a setter.
func (g *Gauge) Replace(fill func(set func(v float64, labelValues ...string))) {
	next := map[string]*float64{}
	fill(func(v float64, labelValues ...string) {
		val := v
		next[g.key(labelValues)] = &val
	})
	g.mu.Lock()
	g.values = next
	g.mu.Unlock()
}

func (g *Gauge) write(b *strings.Builder) {
	g.mu.Lock()
	defer g.mu.Unlock()
	printf(b, "# HELP %s %s\n# TYPE %s gauge\n", g.n, g.help, g.n)
	for _, k := range sortedKeys(g.values) {
		printf(b, "%s%s %s\n", g.n, g.render(k), formatFloat(*g.values[k]))
	}
}

// Histogram ------------------------------------------------------------

// Histogram counts observations into buckets.
type Histogram struct {
	n, help string
	buckets []float64
	mu      sync.Mutex
	labels  labelled
	series  map[string]*histSeries
}

type histSeries struct {
	counts []uint64
	sum    float64
	count  uint64
}

// NewHistogram registers a histogram with the given upper bounds.
func (r *Registry) NewHistogram(name, help string, buckets []float64, labels ...string) *Histogram {
	b := append([]float64(nil), buckets...)
	sort.Float64s(b)
	h := &Histogram{n: name, help: help, buckets: b, labels: newLabelled(labels), series: map[string]*histSeries{}}
	r.add(h)
	return h
}

func (h *Histogram) name() string { return h.n }

// Observe records one value.
func (h *Histogram) Observe(v float64, labelValues ...string) {
	k := h.labels.key(labelValues)
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.series[k]
	if !ok {
		s = &histSeries{counts: make([]uint64, len(h.buckets))}
		h.series[k] = s
	}
	for i, ub := range h.buckets {
		if v <= ub {
			s.counts[i]++
		}
	}
	s.sum += v
	s.count++
}

func (h *Histogram) write(b *strings.Builder) {
	h.mu.Lock()
	defer h.mu.Unlock()
	printf(b, "# HELP %s %s\n# TYPE %s histogram\n", h.n, h.help, h.n)
	keys := make([]string, 0, len(h.series))
	for k := range h.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := h.series[k]
		for i, ub := range h.buckets {
			printf(b, "%s_bucket%s %d\n", h.n, h.labels.render(k, "le", formatFloat(ub)), s.counts[i])
		}
		printf(b, "%s_bucket%s %d\n", h.n, h.labels.render(k, "le", "+Inf"), s.count)
		printf(b, "%s_sum%s %s\n", h.n, h.labels.render(k), formatFloat(s.sum))
		printf(b, "%s_count%s %d\n", h.n, h.labels.render(k), s.count)
	}
}

func sortedKeys(m map[string]*float64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
