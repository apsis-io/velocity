package xray

import (
	"bufio"
	"cmp"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Snapshot is a point-in-time view of all metrics in a Registry.
type Snapshot struct {
	Timestamp time.Time        `json:"timestamp"`
	Metrics   []MetricSnapshot `json:"metrics"`
}

// MetricSnapshot captures one metric family and its sorted samples.
type MetricSnapshot struct {
	Name    string           `json:"name"`
	Help    string           `json:"help,omitempty"`
	Kind    string           `json:"kind"`
	Samples []SampleSnapshot `json:"samples"`
}

// SampleSnapshot is the JSON-serializable representation of a Sample.
type SampleSnapshot struct {
	Labels  []Label  `json:"labels,omitempty"`
	Value   float64  `json:"value,omitempty"`
	Buckets []Bucket `json:"buckets,omitempty"`
	Count   uint64   `json:"count,omitempty"`
	Sum     float64  `json:"sum,omitempty"`
}

// collectAll gathers all registered families and collector samples grouped by
// metric name in deterministic sorted order.
func (r *Registry) collectAll() []MetricSnapshot {
	grouped := make(map[string]*MetricSnapshot)
	add := func(s Sample) {
		ms, ok := grouped[s.Name]
		if !ok {
			ms = &MetricSnapshot{
				Name: s.Name,
				Help: s.Help,
				Kind: s.Kind.String(),
			}
			grouped[s.Name] = ms
		} else if ms.Help == "" && s.Help != "" {
			ms.Help = s.Help
		}

		ms.Samples = append(ms.Samples, SampleSnapshot{
			Labels:  s.Labels,
			Value:   s.Value,
			Buckets: s.Buckets,
			Count:   s.Count,
			Sum:     s.Sum,
		})
	}

	r.families.Range(func(_ string, fam metricFamily) {
		fam.collect(add)
	})
	r.collectors.Range(func(_ string, c Collector) {
		c.Collect(add)
	})

	out := make([]MetricSnapshot, 0, len(grouped))
	for _, ms := range grouped {
		slices.SortFunc(ms.Samples, compareSampleLabels)
		out = append(out, *ms)
	}

	slices.SortFunc(out, func(a, b MetricSnapshot) int {
		return cmp.Compare(a.Name, b.Name)
	})

	return out
}

func compareSampleLabels(a, b SampleSnapshot) int {
	n := min(len(a.Labels), len(b.Labels))
	for i := range n {
		if c := cmp.Compare(a.Labels[i].Name, b.Labels[i].Name); c != 0 {
			return c
		}

		if c := cmp.Compare(a.Labels[i].Value, b.Labels[i].Value); c != 0 {
			return c
		}
	}

	return cmp.Compare(len(a.Labels), len(b.Labels))
}

// Snapshot returns a deterministically sorted snapshot of all metrics in r.
func (r *Registry) Snapshot() Snapshot {
	return Snapshot{
		Timestamp: time.Now().UTC(),
		Metrics:   r.collectAll(),
	}
}

// WritePrometheus encodes all metrics in r in Prometheus text exposition
// format 0.0.4.
func (r *Registry) WritePrometheus(w io.Writer) error {
	bw := bufio.NewWriter(w)
	families := r.collectAll()

	for _, fam := range families {
		if fam.Help != "" {
			if _, err := bw.WriteString("# HELP " + fam.Name + " " + escapePromHelp(fam.Help) + "\n"); err != nil {
				return err
			}
		}

		if _, err := bw.WriteString("# TYPE " + fam.Name + " " + fam.Kind + "\n"); err != nil {
			return err
		}

		for _, s := range fam.Samples {
			if fam.Kind == KindHistogram.String() {
				if err := writePromHistogram(bw, fam.Name, s); err != nil {
					return err
				}

				continue
			}

			if _, err := bw.WriteString(fam.Name); err != nil {
				return err
			}

			if err := writePromLabels(bw, s.Labels, nil); err != nil {
				return err
			}

			if _, err := bw.WriteString(" " + formatPromFloat(s.Value) + "\n"); err != nil {
				return err
			}
		}
	}

	return bw.Flush()
}

func writePromHistogram(bw *bufio.Writer, name string, s SampleSnapshot) error {
	for _, b := range s.Buckets {
		extra := &Label{Name: "le", Value: formatPromFloat(b.LE)}

		if _, err := bw.WriteString(name + "_bucket"); err != nil {
			return err
		}

		if err := writePromLabels(bw, s.Labels, extra); err != nil {
			return err
		}

		if _, err := bw.WriteString(" " + strconv.FormatUint(b.Count, 10) + "\n"); err != nil {
			return err
		}
	}

	inf := &Label{Name: "le", Value: "+Inf"}

	if _, err := bw.WriteString(name + "_bucket"); err != nil {
		return err
	}

	if err := writePromLabels(bw, s.Labels, inf); err != nil {
		return err
	}

	if _, err := bw.WriteString(" " + strconv.FormatUint(s.Count, 10) + "\n"); err != nil {
		return err
	}

	if _, err := bw.WriteString(name + "_sum"); err != nil {
		return err
	}

	if err := writePromLabels(bw, s.Labels, nil); err != nil {
		return err
	}

	if _, err := bw.WriteString(" " + formatPromFloat(s.Sum) + "\n"); err != nil {
		return err
	}

	if _, err := bw.WriteString(name + "_count"); err != nil {
		return err
	}

	if err := writePromLabels(bw, s.Labels, nil); err != nil {
		return err
	}

	_, err := bw.WriteString(" " + strconv.FormatUint(s.Count, 10) + "\n")

	return err
}

func writePromLabels(bw *bufio.Writer, labels []Label, extra *Label) error {
	if len(labels) == 0 && extra == nil {
		return nil
	}

	if err := bw.WriteByte('{'); err != nil {
		return err
	}

	wrote := false
	for _, l := range labels {
		if wrote {
			if err := bw.WriteByte(','); err != nil {
				return err
			}
		}

		if _, err := bw.WriteString(l.Name + `="` + escapePromLabel(l.Value) + `"`); err != nil {
			return err
		}

		wrote = true
	}

	if extra != nil {
		if wrote {
			if err := bw.WriteByte(','); err != nil {
				return err
			}
		}

		if _, err := bw.WriteString(extra.Name + `="` + escapePromLabel(extra.Value) + `"`); err != nil {
			return err
		}
	}

	return bw.WriteByte('}')
}

func escapePromHelp(s string) string {
	r := strings.NewReplacer(`\`, `\\`, "\n", `\n`)

	return r.Replace(s)
}

func escapePromLabel(s string) string {
	r := strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

	return r.Replace(s)
}

func formatPromFloat(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	default:
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
}

// Handler returns an http.Handler serving Prometheus text exposition format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_ = r.WritePrometheus(w)
	})
}

// WriteJSON encodes Snapshot() as JSON into w.
func (r *Registry) WriteJSON(w io.Writer) error {
	return json.NewEncoder(w).Encode(r.Snapshot())
}

// JSONHandler returns an http.Handler serving Snapshot() as JSON.
func (r *Registry) JSONHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = r.WriteJSON(w)
	})
}
