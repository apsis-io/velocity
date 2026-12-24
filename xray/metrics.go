package xray

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/apsis-io/velocity/focus"
)

// MetricKind identifies the type of an exported metric.
type MetricKind uint8

const (
	// KindCounter is a monotonically increasing integer counter.
	KindCounter MetricKind = iota + 1
	// KindGauge is an instantaneous floating-point value.
	KindGauge
	// KindHistogram tracks value distributions across fixed upper-bound buckets.
	KindHistogram
)

// String returns the Prometheus type token for k.
func (k MetricKind) String() string {
	switch k {
	case KindCounter:
		return "counter"
	case KindGauge:
		return "gauge"
	case KindHistogram:
		return "histogram"
	default:
		return "untyped"
	}
}

// Label is a single name/value dimension on a metric sample.
type Label struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Bucket is one cumulative upper-bound bucket in a Histogram snapshot.
type Bucket struct {
	LE    float64 `json:"le"`
	Count uint64  `json:"count"`
}

// Sample is a single point-in-time metric observation emitted by a Collector.
type Sample struct {
	Name    string
	Help    string
	Kind    MetricKind
	Labels  []Label
	Value   float64
	Buckets []Bucket
	Count   uint64
	Sum     float64
}

// Collector emits point-in-time samples at scrape time (for example, eBPF
// per-CPU maps or pool.Stats). Implementations must be safe for concurrent use.
type Collector interface {
	Collect(emit func(Sample))
}

// CollectorFunc adapts a function to Collector.
type CollectorFunc func(emit func(Sample))

// Collect invokes f(emit).
func (f CollectorFunc) Collect(emit func(Sample)) { f(emit) }

// DefaultBuckets mirrors standard HTTP/RPC latency buckets in seconds.
var DefaultBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

type metricFamily interface {
	name() string
	help() string
	kind() MetricKind
	collect(emit func(Sample))
}

// RegistryOption configures a Registry constructed by NewRegistry.
type RegistryOption func(*Registry)

// WithNamespace prepends "<ns>_" to every metric registered through the
// Registry's constructor methods.
func WithNamespace(ns string) RegistryOption {
	return func(r *Registry) {
		r.namespace = strings.TrimSuffix(strings.TrimSpace(ns), "_")
	}
}

// Registry owns an explicit, isolated set of metrics and scrape-time
// collectors backed by velocity/focus. There is no global default registry and
// no init-time registration.
type Registry struct {
	namespace  string
	families   *focus.Focus[string, metricFamily]
	collectors *focus.Focus[string, Collector]
}

// NewRegistry creates an empty Registry.
func NewRegistry(opts ...RegistryOption) *Registry {
	r := &Registry{
		families:   focus.New[string, metricFamily](),
		collectors: focus.New[string, Collector](),
	}

	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}

	return r
}

func (r *Registry) fullName(name string) string {
	if r.namespace == "" {
		return name
	}

	return r.namespace + "_" + name
}

// RegisterCollector registers a named scrape-time Collector. Registering the
// same name replaces the previous collector.
func (r *Registry) RegisterCollector(name string, c Collector) {
	if c == nil {
		r.collectors.Delete(name)

		return
	}

	r.collectors.Set(name, c)
}

// UnregisterCollector removes a previously registered collector by name.
func (r *Registry) UnregisterCollector(name string) {
	r.collectors.Delete(name)
}

// Counter is a lock-free monotonically increasing counter.
type Counter struct {
	val atomic.Uint64
}

// Inc increments the counter by 1.
func (c *Counter) Inc() { c.val.Add(1) }

// Add increments the counter by delta.
func (c *Counter) Add(delta uint64) { c.val.Add(delta) }

// Value returns the current counter value.
func (c *Counter) Value() uint64 { return c.val.Load() }

// CounterFamily wraps a single Counter stored in a Registry.
type CounterFamily struct {
	Counter

	mName string
	mHelp string
}

func (f *CounterFamily) name() string     { return f.mName }
func (f *CounterFamily) help() string     { return f.mHelp }
func (f *CounterFamily) kind() MetricKind { return KindCounter }
func (f *CounterFamily) collect(emit func(Sample)) {
	emit(Sample{
		Name:  f.mName,
		Help:  f.mHelp,
		Kind:  KindCounter,
		Value: float64(f.Value()),
	})
}

// Counter registers or returns a Counter in r.
func (r *Registry) Counter(name, help string) *Counter {
	fn := r.fullName(name)
	fam := &CounterFamily{mName: fn, mHelp: help}
	actual, _ := r.families.GetOrSet(fn, fam)

	if cf, ok := actual.(*CounterFamily); ok {
		return &cf.Counter
	}

	panic(fmt.Sprintf("xray: metric %q already registered with incompatible type %T", fn, actual))
}

// CounterVec holds counters partitioned by a fixed set of label names.
type CounterVec struct {
	mName      string
	mHelp      string
	labelNames []string
	series     *focus.Focus[string, *Counter]
}

func (v *CounterVec) name() string     { return v.mName }
func (v *CounterVec) help() string     { return v.mHelp }
func (v *CounterVec) kind() MetricKind { return KindCounter }

// With returns the Counter for the given positional label values.
func (v *CounterVec) With(values ...string) *Counter {
	key := encodeLabelKey(v.labelNames, values)
	if c, ok := v.series.Get(key); ok {
		return c
	}

	c, _ := v.series.GetOrSet(key, &Counter{})

	return c
}

func (v *CounterVec) collect(emit func(Sample)) {
	v.series.Range(func(k string, c *Counter) {
		emit(Sample{
			Name:   v.mName,
			Help:   v.mHelp,
			Kind:   KindCounter,
			Labels: decodeLabelKey(v.labelNames, k),
			Value:  float64(c.Value()),
		})
	})
}

// CounterVec registers or returns a CounterVec in r.
func (r *Registry) CounterVec(name, help string, labelNames ...string) *CounterVec {
	fn := r.fullName(name)
	fam := &CounterVec{
		mName:      fn,
		mHelp:      help,
		labelNames: slices.Clone(labelNames),
		series:     focus.New[string, *Counter](),
	}
	actual, _ := r.families.GetOrSet(fn, fam)

	if cv, ok := actual.(*CounterVec); ok {
		return cv
	}

	panic(fmt.Sprintf("xray: metric %q already registered with incompatible type %T", fn, actual))
}

// Gauge is a lock-free floating-point gauge.
type Gauge struct {
	bits atomic.Uint64
}

// Set stores v.
func (g *Gauge) Set(v float64) { g.bits.Store(math.Float64bits(v)) }

// Inc increments the gauge by 1.
func (g *Gauge) Inc() { g.Add(1) }

// Dec decrements the gauge by 1.
func (g *Gauge) Dec() { g.Add(-1) }

// Add atomically adds delta to the gauge.
func (g *Gauge) Add(delta float64) {
	for {
		old := g.bits.Load()
		next := math.Float64bits(math.Float64frombits(old) + delta)

		if g.bits.CompareAndSwap(old, next) {
			return
		}
	}
}

// Value returns the current gauge value.
func (g *Gauge) Value() float64 { return math.Float64frombits(g.bits.Load()) }

type gaugeFamily struct {
	Gauge

	mName string
	mHelp string
}

func (f *gaugeFamily) name() string     { return f.mName }
func (f *gaugeFamily) help() string     { return f.mHelp }
func (f *gaugeFamily) kind() MetricKind { return KindGauge }
func (f *gaugeFamily) collect(emit func(Sample)) {
	emit(Sample{
		Name:  f.mName,
		Help:  f.mHelp,
		Kind:  KindGauge,
		Value: f.Value(),
	})
}

// Gauge registers or returns a Gauge in r.
func (r *Registry) Gauge(name, help string) *Gauge {
	fn := r.fullName(name)
	fam := &gaugeFamily{mName: fn, mHelp: help}
	actual, _ := r.families.GetOrSet(fn, fam)

	if gf, ok := actual.(*gaugeFamily); ok {
		return &gf.Gauge
	}

	panic(fmt.Sprintf("xray: metric %q already registered with incompatible type %T", fn, actual))
}

type gaugeFuncFamily struct {
	mName string
	mHelp string
	fn    func() float64
}

func (f *gaugeFuncFamily) name() string     { return f.mName }
func (f *gaugeFuncFamily) help() string     { return f.mHelp }
func (f *gaugeFuncFamily) kind() MetricKind { return KindGauge }
func (f *gaugeFuncFamily) collect(emit func(Sample)) {
	emit(Sample{
		Name:  f.mName,
		Help:  f.mHelp,
		Kind:  KindGauge,
		Value: f.fn(),
	})
}

// GaugeFunc registers a pull-only gauge evaluated at scrape time.
func (r *Registry) GaugeFunc(name, help string, fn func() float64) {
	full := r.fullName(name)
	r.families.Set(full, &gaugeFuncFamily{mName: full, mHelp: help, fn: fn})
}

// GaugeVec holds gauges partitioned by a fixed set of label names.
type GaugeVec struct {
	mName      string
	mHelp      string
	labelNames []string
	series     *focus.Focus[string, *Gauge]
}

func (v *GaugeVec) name() string     { return v.mName }
func (v *GaugeVec) help() string     { return v.mHelp }
func (v *GaugeVec) kind() MetricKind { return KindGauge }

// With returns the Gauge for the given positional label values.
func (v *GaugeVec) With(values ...string) *Gauge {
	key := encodeLabelKey(v.labelNames, values)
	if g, ok := v.series.Get(key); ok {
		return g
	}

	g, _ := v.series.GetOrSet(key, &Gauge{})

	return g
}

func (v *GaugeVec) collect(emit func(Sample)) {
	v.series.Range(func(k string, g *Gauge) {
		emit(Sample{
			Name:   v.mName,
			Help:   v.mHelp,
			Kind:   KindGauge,
			Labels: decodeLabelKey(v.labelNames, k),
			Value:  g.Value(),
		})
	})
}

// GaugeVec registers or returns a GaugeVec in r.
func (r *Registry) GaugeVec(name, help string, labelNames ...string) *GaugeVec {
	fn := r.fullName(name)
	fam := &GaugeVec{
		mName:      fn,
		mHelp:      help,
		labelNames: slices.Clone(labelNames),
		series:     focus.New[string, *Gauge](),
	}
	actual, _ := r.families.GetOrSet(fn, fam)

	if gv, ok := actual.(*GaugeVec); ok {
		return gv
	}

	panic(fmt.Sprintf("xray: metric %q already registered with incompatible type %T", fn, actual))
}

// Histogram records floating-point observations into fixed cumulative upper-bound
// buckets using lock-free atomics.
type Histogram struct {
	bounds  []float64
	buckets []atomic.Uint64
	count   atomic.Uint64
	sumBits atomic.Uint64
}

func newHistogram(bounds []float64) *Histogram {
	b := slices.Clone(bounds)
	if len(b) == 0 {
		b = slices.Clone(DefaultBuckets)
	}

	slices.Sort(b)

	return &Histogram{
		bounds:  b,
		buckets: make([]atomic.Uint64, len(b)),
	}
}

// Observe records v into the histogram.
func (h *Histogram) Observe(v float64) {
	for i, le := range h.bounds {
		if v <= le {
			h.buckets[i].Add(1)
		}
	}

	h.count.Add(1)

	for {
		old := h.sumBits.Load()
		next := math.Float64bits(math.Float64frombits(old) + v)

		if h.sumBits.CompareAndSwap(old, next) {
			return
		}
	}
}

// ObserveDuration records time.Since(start).Seconds().
func (h *Histogram) ObserveDuration(start time.Time) {
	h.Observe(time.Since(start).Seconds())
}

func (h *Histogram) snapshot(name, help string, labels []Label) Sample {
	bs := make([]Bucket, len(h.bounds))
	for i, le := range h.bounds {
		bs[i] = Bucket{LE: le, Count: h.buckets[i].Load()}
	}

	return Sample{
		Name:    name,
		Help:    help,
		Kind:    KindHistogram,
		Labels:  labels,
		Buckets: bs,
		Count:   h.count.Load(),
		Sum:     math.Float64frombits(h.sumBits.Load()),
	}
}

type histogramFamily struct {
	*Histogram

	mName string
	mHelp string
}

func (f *histogramFamily) name() string     { return f.mName }
func (f *histogramFamily) help() string     { return f.mHelp }
func (f *histogramFamily) kind() MetricKind { return KindHistogram }
func (f *histogramFamily) collect(emit func(Sample)) {
	emit(f.snapshot(f.mName, f.mHelp, nil))
}

// Histogram registers or returns a Histogram in r. Passing nil bounds uses
// DefaultBuckets.
func (r *Registry) Histogram(name, help string, bounds []float64) *Histogram {
	fn := r.fullName(name)
	fam := &histogramFamily{
		Histogram: newHistogram(bounds),
		mName:     fn,
		mHelp:     help,
	}
	actual, _ := r.families.GetOrSet(fn, fam)

	if hf, ok := actual.(*histogramFamily); ok {
		return hf.Histogram
	}

	panic(fmt.Sprintf("xray: metric %q already registered with incompatible type %T", fn, actual))
}

// HistogramVec holds histograms partitioned by a fixed set of label names.
type HistogramVec struct {
	mName      string
	mHelp      string
	labelNames []string
	bounds     []float64
	series     *focus.Focus[string, *Histogram]
}

func (v *HistogramVec) name() string     { return v.mName }
func (v *HistogramVec) help() string     { return v.mHelp }
func (v *HistogramVec) kind() MetricKind { return KindHistogram }

// With returns the Histogram for the given positional label values.
func (v *HistogramVec) With(values ...string) *Histogram {
	key := encodeLabelKey(v.labelNames, values)
	if h, ok := v.series.Get(key); ok {
		return h
	}

	h, _ := v.series.GetOrSet(key, newHistogram(v.bounds))

	return h
}

func (v *HistogramVec) collect(emit func(Sample)) {
	v.series.Range(func(k string, h *Histogram) {
		emit(h.snapshot(v.mName, v.mHelp, decodeLabelKey(v.labelNames, k)))
	})
}

// HistogramVec registers or returns a HistogramVec in r. Passing nil bounds
// uses DefaultBuckets.
func (r *Registry) HistogramVec(name, help string, bounds []float64, labelNames ...string) *HistogramVec {
	fn := r.fullName(name)

	b := slices.Clone(bounds)
	if len(b) == 0 {
		b = slices.Clone(DefaultBuckets)
	}

	slices.Sort(b)

	fam := &HistogramVec{
		mName:      fn,
		mHelp:      help,
		labelNames: slices.Clone(labelNames),
		bounds:     b,
		series:     focus.New[string, *Histogram](),
	}
	actual, _ := r.families.GetOrSet(fn, fam)

	if hv, ok := actual.(*HistogramVec); ok {
		return hv
	}

	panic(fmt.Sprintf("xray: metric %q already registered with incompatible type %T", fn, actual))
}

// labelKeySep is ASCII unit separator (0x1f), unlikely in label values.
const labelKeySep = "\x1f"

func encodeLabelKey(names, values []string) string {
	if len(names) == 0 {
		return ""
	}

	if len(values) != len(names) {
		panic(fmt.Sprintf("xray: got %d label values for %d label names %v", len(values), len(names), names))
	}

	if len(values) == 1 {
		return values[0]
	}

	return strings.Join(values, labelKeySep)
}

func decodeLabelKey(names []string, key string) []Label {
	if len(names) == 0 {
		return nil
	}

	parts := strings.Split(key, labelKeySep)
	out := make([]Label, len(names))

	for i, name := range names {
		var val string
		if i < len(parts) {
			val = parts[i]
		}

		out[i] = Label{Name: name, Value: val}
	}

	return out
}
