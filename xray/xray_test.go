package xray_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apsis-io/velocity/async"
	"github.com/apsis-io/velocity/xray"
)

func TestRegistry_MetricsAndPrometheusExport(t *testing.T) {
	reg := xray.NewRegistry(xray.WithNamespace("demo"))

	c := reg.Counter("requests_total", "Total requests.\nLine two.")
	c.Inc()
	c.Add(4)

	cv := reg.CounterVec("http_total", "HTTP responses", "method", "code")
	cv.With("GET", `200"ok`).Inc()
	cv.With("POST", "500").Add(2)

	g := reg.Gauge("inflight", "In-flight requests")
	g.Set(3.5)
	g.Dec()

	reg.GaugeFunc("const_val", "Constant gauge", func() float64 { return 42 })

	h := reg.Histogram("latency_seconds", "Request latency", []float64{0.1, 0.5, 1.0})
	h.Observe(0.05)
	h.Observe(0.3)
	h.Observe(2.0)

	reg.RegisterCollector("ebpf", xray.CollectorFunc(func(emit func(xray.Sample)) {
		emit(xray.Sample{
			Name:   "demo_ebpf_packets",
			Help:   "Kernel packet counter",
			Kind:   xray.KindCounter,
			Labels: []xray.Label{{Name: "reason", Value: "pass"}},
			Value:  7,
		})
	}))

	var buf bytes.Buffer
	if err := reg.WritePrometheus(&buf); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}

	out := buf.String()
	wants := []string{
		`# HELP demo_requests_total Total requests.\nLine two.`,
		`# TYPE demo_requests_total counter`,
		`demo_requests_total 5`,
		`demo_http_total{method="GET",code="200\"ok"} 1`,
		`demo_http_total{method="POST",code="500"} 2`,
		`demo_inflight 2.5`,
		`demo_const_val 42`,
		`demo_latency_seconds_bucket{le="0.1"} 1`,
		`demo_latency_seconds_bucket{le="0.5"} 2`,
		`demo_latency_seconds_bucket{le="1"} 2`,
		`demo_latency_seconds_bucket{le="+Inf"} 3`,
		`demo_latency_seconds_sum 2.35`,
		`demo_latency_seconds_count 3`,
		`demo_ebpf_packets{reason="pass"} 7`,
	}

	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("prometheus output missing %q\ngot:\n%s", want, out)
		}
	}

	// Verify HTTP handler content type and JSON snapshot endpoint.
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}

	jrec := httptest.NewRecorder()
	reg.JSONHandler().ServeHTTP(jrec, httptest.NewRequest(http.MethodGet, "/metrics.json", nil))

	var snap xray.Snapshot
	if err := json.Unmarshal(jrec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}

	if len(snap.Metrics) != 6 {
		t.Errorf("snapshot metrics = %d, want 6", len(snap.Metrics))
	}
}

func TestTraceParent_RoundTripAndValidation(t *testing.T) {
	sc := xray.SpanContext{
		TraceID: xray.NewTraceID(),
		SpanID:  xray.NewSpanID(),
		Flags:   xray.FlagSampled,
	}

	hdr := http.Header{}
	xray.InjectTraceParent(hdr, sc)

	got, ok := xray.ExtractTraceParent(hdr)
	if !ok {
		t.Fatalf("ExtractTraceParent failed for %q", hdr.Get(xray.TraceParentHeader))
	}

	if got != sc {
		t.Fatalf("got %+v, want %+v", got, sc)
	}

	bad := []string{
		"",
		"01-0102030405060708090a0b0c0d0e0f10-0102030405060708-01",
		"00-00000000000000000000000000000000-0102030405060708-01",
		"00-0102030405060708090a0b0c0d0e0f10-0000000000000000-01",
		"not-a-traceparent",
	}

	for _, raw := range bad {
		if _, ok := xray.ParseTraceParent(raw); ok {
			t.Errorf("ParseTraceParent(%q) succeeded, want false", raw)
		}
	}
}

func TestTracer_ParentChildRingSinkAndObserver(t *testing.T) {
	ring := xray.NewRingSink(2)
	reg := xray.NewRegistry()
	durHist := reg.HistogramVec("span_duration_seconds", "Span durations", nil, "name")

	tracer := xray.NewTracer(
		xray.WithSink(ring),
		xray.WithObserver(func(name string, d time.Duration, _ error) {
			durHist.With(name).Observe(d.Seconds())
		}),
	)

	ctx, root := tracer.Start(context.Background(), "root", xray.String("k", "v"))
	_, child := tracer.Start(ctx, "child", xray.Int("n", 7))
	child.SetError(errors.New("boom"))
	child.End()
	child.End() // idempotent
	root.End()

	// Third span wraps the capacity-2 ring buffer.
	_, third := tracer.Start(context.Background(), "third")
	third.End()

	if ring.Len() != 2 || ring.Dropped() != 1 {
		t.Fatalf("ring len=%d dropped=%d, want len=2 dropped=1", ring.Len(), ring.Dropped())
	}

	recent := ring.Recent(0)
	if len(recent) != 2 || recent[0].Name != "third" || recent[1].Name != "root" {
		t.Fatalf("unexpected recent ordering: %+v", recent)
	}

	if child.Context().TraceID != root.Context().TraceID {
		t.Fatal("child did not inherit root TraceID")
	}

	if child.Context().SpanID == root.Context().SpanID {
		t.Fatal("child reused root SpanID")
	}

	snap := reg.Snapshot()
	if len(snap.Metrics) != 1 || len(snap.Metrics[0].Samples) != 3 {
		t.Fatalf("expected 3 span duration samples, got %+v", snap.Metrics)
	}
}

func TestTracer_DisabledZeroAllocs(t *testing.T) {
	tracer := xray.NewTracer(xray.WithEnabled(false))
	ctx := context.Background()

	allocs := testing.AllocsPerRun(100, func() {
		c, sp := tracer.Start(ctx, "op", xray.String("k", "v"))
		_ = c

		sp.SetError(nil)
		sp.AddAttrs(xray.Bool("ok", true))
		sp.End()
	})
	if allocs != 0 {
		t.Fatalf("disabled tracer Start/End allocs = %v, want 0", allocs)
	}
}

func TestXray_ConcurrentStress(t *testing.T) {
	reg := xray.NewRegistry()
	cv := reg.CounterVec("ops_total", "Ops", "worker")
	hv := reg.HistogramVec("op_seconds", "Op duration", nil, "worker")
	ring := xray.NewRingSink(64)
	tracer := xray.NewTracer(
		xray.WithSink(ring),
		xray.WithObserver(func(name string, d time.Duration, _ error) {
			hv.With(name).Observe(d.Seconds())
		}),
	)

	const workers, iters = 8, 200

	var g async.Group

	for w := range workers {
		name := "w" + string(rune('0'+w))

		if err := g.Go(func() {
			for range iters {
				_, sp := tracer.Start(context.Background(), name)
				cv.With(name).Inc()
				sp.End()
			}
		}); err != nil {
			t.Fatalf("group go: %v", err)
		}
	}

	g.Wait()

	var buf bytes.Buffer
	if err := reg.WritePrometheus(&buf); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}

	for w := range workers {
		want := `ops_total{worker="w` + string(rune('0'+w)) + `"} 200`
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
}
