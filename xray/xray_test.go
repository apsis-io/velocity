package xray_test

import (
	"bytes"
	"context"
	"encoding/hex"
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

// A fixed-size byte array marshals to JSON as an array of decimal numbers,
// which is not a trace ID any backend can read. MarshalText turns both ID
// types into W3C hex strings, and omitzero is what lets a root span omit
// parentSpanId at all: omitempty never fires on a non-slice array.
func TestSpanRecordJSONHexIDsAndRootParent(t *testing.T) {
	trace, span, parent := xray.NewTraceID(), xray.NewSpanID(), xray.NewSpanID()

	child := xray.SpanRecord{
		TraceID:      trace,
		SpanID:       span,
		ParentSpanID: parent,
		Name:         "child",
		Attrs:        []xray.Attr{{Key: "k", Value: "v"}},
	}

	b, err := json.Marshal(child)
	if err != nil {
		t.Fatal(err)
	}

	var back xray.SpanRecord
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if back.TraceID != trace || back.SpanID != span || back.ParentSpanID != parent {
		t.Fatalf("round-trip mismatch: got %s/%s/%s", back.TraceID, back.SpanID, back.ParentSpanID)
	}

	root, err := json.Marshal(xray.SpanRecord{TraceID: trace, SpanID: span, Name: "root"})
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(root), "parentSpanId") {
		t.Fatalf("root span serialized a parentSpanId: %s", root)
	}

	if !strings.Contains(string(b), `"traceId":"`+trace.String()+`"`) {
		t.Fatalf("traceId is not a hex string: %s", b)
	}
}

func TestTraceIDSpanIDTextRoundTrip(t *testing.T) {
	trace, span := xray.NewTraceID(), xray.NewSpanID()

	traceBack, err := hex.DecodeString(trace.String())
	if err != nil {
		t.Fatal(err)
	}

	var id xray.TraceID
	if err := json.Unmarshal([]byte(`"`+trace.String()+`"`), &id); err != nil {
		t.Fatalf("unmarshal TraceID: %v", err)
	}

	if !bytes.Equal(id[:], traceBack) {
		t.Fatalf("TraceID text round-trip mismatch")
	}

	var sid xray.SpanID
	if err := sid.UnmarshalText([]byte(span.String())); err != nil {
		t.Fatalf("unmarshal SpanID: %v", err)
	}

	if sid != span {
		t.Fatalf("SpanID text round-trip mismatch")
	}

	if err := sid.UnmarshalText([]byte("UPPERCASE")); err == nil {
		t.Fatal("UnmarshalText accepted a non-hex span id")
	}
}

// An invalid context must not format as a plausible header string: anything
// piped through sc.TraceParent() lands downstream verbatim.
func TestTraceParentOfInvalidContextIsEmpty(t *testing.T) {
	if got := (xray.SpanContext{}).TraceParent(); got != "" {
		t.Fatalf("invalid SpanContext.TraceParent = %q, want empty", got)
	}
}

// W3C traceparent hex is lowercase; encoding/hex would also accept uppercase,
// which the conformance suite rejects.
func TestParseTraceParentRejectsUppercaseHex(t *testing.T) {
	bad := []string{
		"00-0102030405060708090A0B0C0D0E0F10-0102030405060708-01",
		"00-0102030405060708090a0b0c0d0e0f10-010203040506070A-01",
		"00-0102030405060708090a0b0c0d0e0f10-0102030405060708-0A",
	}

	for _, raw := range bad {
		if _, ok := xray.ParseTraceParent(raw); ok {
			t.Errorf("ParseTraceParent(%q) accepted uppercase hex", raw)
		}
	}
}

// A nil ctx must fail in every mode the tracer can be in: the bug this pins
// is a call site that passes nil through unit tests with tracing disabled and
// panics in context.WithValue once production turns tracing on.
func TestTracerNilContextPanicsInEveryMode(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		tracer := xray.NewTracer(xray.WithEnabled(enabled))

		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("enabled=%v: nil ctx was accepted", enabled)
				}
			}()

			tracer.Start(nil, "op") /* a nil context is exactly what is under test */ //lint:ignore SA1012 a nil context is what is under test
		}()
	}
}

// The parent's sampled decision travels: a -00 upstream must not come back
// -01 from this service, or every downstream sees a forced sample storm.
func TestTracerInheritsParentFlags(t *testing.T) {
	tracer := xray.NewTracer(xray.WithEnabled(false)) // recording is irrelevant here

	unsampled := xray.SpanContext{TraceID: xray.NewTraceID(), SpanID: xray.NewSpanID()}
	ctx, _ := tracer.Start(xray.ContextWithSpanContext(context.Background(), unsampled), "root")

	if got := xray.SpanFromContext(ctx); got.IsSampled() {
		t.Fatalf("child of an unsampled parent came back sampled: %+v", got)
	}

	if got := xray.SpanFromContext(ctx); got.TraceID != unsampled.TraceID {
		t.Fatalf("child did not inherit the parent trace: %+v", got)
	}
}

// SetError and AddAttrs race End from a defer and a watchdog in real code;
// the mutex must make that boring under -race, and the record in the sink
// must not change after End.
func TestSpanMutationAfterEndIsIgnoredAndRaceFree(t *testing.T) {
	ring := xray.NewRingSink(1)
	tracer := xray.NewTracer(xray.WithSink(ring))

	_, sp := tracer.Start(context.Background(), "racy", xray.String("a", "1"))
	sp.End()
	sp.SetError(errors.New("late"))
	sp.AddAttrs(xray.String("b", "2"))

	rec := ring.Recent(1)[0]
	if len(rec.Attrs) != 1 || rec.Err != "" {
		t.Fatalf("record mutated after End: %+v", rec)
	}

	var g async.Group

	if err := g.Go(func() {
		for range 200 {
			sp.SetError(errors.New("racing"))
			sp.AddAttrs(xray.Int("i", 1))
		}
	}); err != nil {
		t.Fatal(err)
	}

	if err := g.Go(func() {
		for range 200 {
			sp.End()
		}
	}); err != nil {
		t.Fatal(err)
	}

	g.Wait()
}

// A span's whole lifecycle costs three allocations: the span itself (its
// first four attributes ride in an inline array — the separate attrs slice
// is gone), the context wrapper, and the context's boxed value. The inline
// buffer is what this test pins: it fails if Start starts allocating for
// attributes again.
func TestTracerEnabledSpanAllocBudget(t *testing.T) {
	tracer := xray.NewTracer(xray.WithSink(xray.NewRingSink(4)))
	errBoom := errors.New("x")

	allocs := testing.AllocsPerRun(100, func() {
		ctx, sp := tracer.Start(context.Background(), "op", xray.String("k", "v"), xray.Int("n", 1))
		_ = ctx

		sp.SetError(errBoom)
		sp.End()
	})

	if allocs != 3 {
		t.Fatalf("enabled span allocs = %v, want 3 (span, context wrapper, boxed value)", allocs)
	}
}
