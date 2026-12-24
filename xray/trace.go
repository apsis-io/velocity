package xray

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// TraceParentHeader is the canonical W3C Trace Context HTTP header name.
const TraceParentHeader = "traceparent"

// TraceFlags holds W3C trace flags.
type TraceFlags byte

const (
	// FlagSampled marks a trace context as sampled (bit 0).
	FlagSampled TraceFlags = 0x01
)

// TraceID is a 128-bit W3C trace identifier.
type TraceID [16]byte

// IsValid reports whether id is non-zero.
func (id TraceID) IsValid() bool { return id != TraceID{} }

// String returns the 32-char lowercase hex representation.
func (id TraceID) String() string { return hex.EncodeToString(id[:]) }

// AppendText appends the 32-char lowercase hex representation, implementing
// encoding.TextAppender.
func (id TraceID) AppendText(dst []byte) ([]byte, error) {
	return hex.AppendEncode(dst, id[:]), nil
}

// MarshalText returns the 32-char lowercase hex representation. Without it,
// encoding/json would render the fixed-size array as a JSON array of decimal
// byte values; with it, a TraceID marshals as a W3C hex string.
func (id TraceID) MarshalText() ([]byte, error) {
	dst := make([]byte, 0, 32)

	return id.AppendText(dst)
}

// UnmarshalText parses the 32-char lowercase hex representation.
func (id *TraceID) UnmarshalText(text []byte) error {
	if len(text) != 32 || !decodeLowerHex(id[:], string(text)) {
		return fmt.Errorf("xray: invalid TraceID %q", text)
	}

	return nil
}

// SpanID is a 64-bit W3C span identifier.
type SpanID [8]byte

// IsValid reports whether id is non-zero.
func (id SpanID) IsValid() bool { return id != SpanID{} }

// String returns the 16-char lowercase hex representation.
func (id SpanID) String() string { return hex.EncodeToString(id[:]) }

// AppendText appends the 16-char lowercase hex representation, implementing
// encoding.TextAppender.
func (id SpanID) AppendText(dst []byte) ([]byte, error) {
	return hex.AppendEncode(dst, id[:]), nil
}

// MarshalText returns the 16-char lowercase hex representation (see TraceID).
func (id SpanID) MarshalText() ([]byte, error) {
	dst := make([]byte, 0, 16)

	return id.AppendText(dst)
}

// UnmarshalText parses the 16-char lowercase hex representation.
func (id *SpanID) UnmarshalText(text []byte) error {
	if len(text) != 16 || !decodeLowerHex(id[:], string(text)) {
		return fmt.Errorf("xray: invalid SpanID %q", text)
	}

	return nil
}

// SpanContext carries trace correlation identifiers across goroutines and RPCs.
type SpanContext struct {
	TraceID TraceID
	SpanID  SpanID
	Flags   TraceFlags
}

// IsValid reports whether both TraceID and SpanID are non-zero.
func (sc SpanContext) IsValid() bool {
	return sc.TraceID.IsValid() && sc.SpanID.IsValid()
}

// IsSampled reports whether the sampled flag is set.
func (sc SpanContext) IsSampled() bool {
	return sc.Flags&FlagSampled != 0
}

// TraceParent formats sc as a W3C traceparent header value:
// "00-<trace-id>-<span-id>-<flags>". An invalid sc returns "", so a value
// piped straight into gRPC metadata or a Kafka header never carries an
// all-zeros header that every downstream would have to reject.
func (sc SpanContext) TraceParent() string {
	if !sc.IsValid() {
		return ""
	}

	const digits = "0123456789abcdef"

	var buf [55]byte

	buf[0] = '0'
	buf[1] = '0'
	buf[2] = '-'
	hex.Encode(buf[3:35], sc.TraceID[:])
	buf[35] = '-'
	hex.Encode(buf[36:52], sc.SpanID[:])
	buf[52] = '-'
	buf[53] = digits[sc.Flags>>4]
	buf[54] = digits[sc.Flags&0x0f]

	return string(buf[:])
}

// ParseTraceParent parses a W3C traceparent header value (version 00). Hex is
// required to be lowercase — encoding/hex would also accept uppercase, which
// the W3C conformance suite rejects.
func ParseTraceParent(header string) (SpanContext, bool) {
	s := strings.TrimSpace(header)
	if len(s) != 55 || s[2] != '-' || s[35] != '-' || s[52] != '-' {
		return SpanContext{}, false
	}

	if s[0] != '0' || s[1] != '0' {
		return SpanContext{}, false
	}

	var sc SpanContext

	if !decodeLowerHex(sc.TraceID[:], s[3:35]) {
		return SpanContext{}, false
	}

	if !decodeLowerHex(sc.SpanID[:], s[36:52]) {
		return SpanContext{}, false
	}

	var flags [1]byte
	if !decodeLowerHex(flags[:], s[53:55]) {
		return SpanContext{}, false
	}

	sc.Flags = TraceFlags(flags[0])
	if !sc.IsValid() {
		return SpanContext{}, false
	}

	return sc, true
}

// decodeLowerHex decodes src as strictly lowercase hex into dst, reporting
// success. hex.Decode would accept uppercase digits, which the W3C Trace
// Context spec forbids in a traceparent header, and taking the bytes as a
// string walk keeps the []byte(s[...]) conversions off the escape analysis
// path. The ID fields decode through it, so no allocation happens here.
func decodeLowerHex(dst []byte, src string) bool {
	if len(src) != 2*len(dst) {
		return false
	}

	for i := range dst {
		hi := fromLowerHexNibble(src[2*i])
		if hi < 0 {
			return false
		}

		lo := fromLowerHexNibble(src[2*i+1])
		if lo < 0 {
			return false
		}

		dst[i] = byte(hi)<<4 | byte(lo)
	}

	return true
}

func fromLowerHexNibble(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	default:
		return -1
	}
}

// InjectTraceParent writes sc into h as a W3C traceparent header.
func InjectTraceParent(h http.Header, sc SpanContext) {
	if h == nil || !sc.IsValid() {
		return
	}

	h.Set(TraceParentHeader, sc.TraceParent())
}

// ExtractTraceParent parses a W3C traceparent header from h.
func ExtractTraceParent(h http.Header) (SpanContext, bool) {
	if h == nil {
		return SpanContext{}, false
	}

	return ParseTraceParent(h.Get(TraceParentHeader))
}

var (
	idSeedOnce sync.Once
	idSeedHi   uint64
	idSeedLo   uint64
	idCounter  atomic.Uint64
)

func initIDSeed() {
	var b [16]byte

	_, _ = rand.Read(b[:])
	idSeedHi = binary.LittleEndian.Uint64(b[:8])
	idSeedLo = binary.LittleEndian.Uint64(b[8:])
}

func splitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb

	return x ^ (x >> 31)
}

// NewTraceID generates a non-zero 128-bit trace ID without heap allocation.
func NewTraceID() TraceID {
	idSeedOnce.Do(initIDSeed)

	seq := idCounter.Add(1)

	var id TraceID

	binary.LittleEndian.PutUint64(id[:8], splitMix64(idSeedHi^seq))
	binary.LittleEndian.PutUint64(id[8:], splitMix64(idSeedLo+(seq*0x9e3779b97f4a7c15)))

	if !id.IsValid() {
		id[15] = 1
	}

	return id
}

// NewSpanID generates a non-zero 64-bit span ID without heap allocation.
func NewSpanID() SpanID {
	idSeedOnce.Do(initIDSeed)

	seq := idCounter.Add(1)

	var id SpanID

	binary.LittleEndian.PutUint64(id[:], splitMix64(idSeedLo^seq))

	if !id.IsValid() {
		id[7] = 1
	}

	return id
}

// Attr is a flat key/value span attribute with no map or interface boxing.
type Attr struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// String constructs a string attribute.
func String(key, val string) Attr { return Attr{Key: key, Value: val} }

// Int constructs an integer attribute.
func Int(key string, val int) Attr { return Attr{Key: key, Value: strconv.Itoa(val)} }

// Int64 constructs a 64-bit integer attribute.
func Int64(key string, val int64) Attr { return Attr{Key: key, Value: strconv.FormatInt(val, 10)} }

// Bool constructs a boolean attribute.
func Bool(key string, val bool) Attr { return Attr{Key: key, Value: strconv.FormatBool(val)} }

// Duration constructs a duration attribute.
func Duration(key string, val time.Duration) Attr { return Attr{Key: key, Value: val.String()} }

// SpanRecord is an immutable completed span emitted to a Sink.
type SpanRecord struct {
	TraceID TraceID `json:"traceId"`
	SpanID  SpanID  `json:"spanId"`
	// omitzero, not omitempty: omitempty never fires on a fixed-size array, so
	// omitempty would emit an all-zero parentSpanId on every root span.
	ParentSpanID SpanID        `json:"parentSpanId,omitzero"`
	Name         string        `json:"name"`
	Start        time.Time     `json:"start"`
	Duration     time.Duration `json:"duration"`
	Err          string        `json:"err,omitempty"`
	Attrs        []Attr        `json:"attrs,omitempty"`
}

// Sink consumes completed SpanRecords.
type Sink interface {
	Record(SpanRecord)
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(SpanRecord)

// Record invokes f(rec).
func (f SinkFunc) Record(rec SpanRecord) { f(rec) }

// RingSink is a bounded in-memory ring buffer storing recent SpanRecords.
type RingSink struct {
	mu      sync.Mutex
	buf     []SpanRecord
	head    int
	count   int
	dropped uint64
}

// NewRingSink creates a RingSink holding at most capacity records.
func NewRingSink(capacity int) *RingSink {
	if capacity <= 0 {
		capacity = 256
	}

	return &RingSink{buf: make([]SpanRecord, capacity)}
}

// Record appends rec, overwriting the oldest entry when full.
func (s *RingSink) Record(rec SpanRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.count == len(s.buf) {
		s.dropped++
	} else {
		s.count++
	}

	s.buf[s.head] = rec
	s.head = (s.head + 1) % len(s.buf)
}

// Recent returns up to limit most recent records, newest first. Passing
// limit <= 0 returns all retained records.
func (s *RingSink) Recent(limit int) []SpanRecord {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := s.count
	if limit > 0 && limit < n {
		n = limit
	}

	out := make([]SpanRecord, n)
	capLen := len(s.buf)

	for i := range n {
		idx := (s.head - 1 - i + capLen) % capLen
		out[i] = s.buf[idx]
	}

	return out
}

// Len returns the number of retained records.
func (s *RingSink) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.count
}

// Dropped returns the number of overwritten records since creation.
func (s *RingSink) Dropped() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.dropped
}

type spanCtxKey struct{}

// ContextWithSpanContext stores sc in ctx for downstream child spans.
func ContextWithSpanContext(ctx context.Context, sc SpanContext) context.Context {
	return context.WithValue(ctx, spanCtxKey{}, sc)
}

// SpanFromContext returns the SpanContext carried by ctx, if any.
func SpanFromContext(ctx context.Context) SpanContext {
	if ctx == nil {
		return SpanContext{}
	}

	if sc, ok := ctx.Value(spanCtxKey{}).(SpanContext); ok {
		return sc
	}

	return SpanContext{}
}

// TracerOption configures a Tracer constructed by NewTracer.
type TracerOption func(*Tracer)

// WithEnabled toggles span recording. When disabled, Start returns ctx
// unchanged and a nil *Span with zero heap allocation.
func WithEnabled(enabled bool) TracerOption {
	return func(t *Tracer) { t.enabled = enabled }
}

// WithSink configures where completed spans are emitted.
func WithSink(sink Sink) TracerOption {
	return func(t *Tracer) { t.sink = sink }
}

// WithObserver registers a callback invoked on Span.End with the span name,
// duration, and error (useful for feeding an xray.HistogramVec directly).
func WithObserver(fn func(name string, d time.Duration, err error)) TracerOption {
	return func(t *Tracer) { t.observer = fn }
}

// Tracer creates lightweight, low-allocation spans. There is no global default.
type Tracer struct {
	enabled  bool
	sink     Sink
	observer func(name string, d time.Duration, err error)
}

// NewTracer creates a Tracer. It is enabled by default unless WithEnabled(false)
// is passed.
func NewTracer(opts ...TracerOption) *Tracer {
	t := &Tracer{enabled: true}

	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}

	return t
}

// Start begins a span linked to any SpanContext already in ctx. When t is nil
// or disabled, it returns ctx unchanged and a nil *Span with zero allocations.
//
// A nil ctx is rejected in every mode — enabled and disabled alike — with a
// panic carrying the package name, so a call site that passes nil cannot pass
// unit tests with tracing off and panic in production with tracing on.
//
// The flags of a valid parent are inherited, so an upstream unsampled
// decision (-00) propagates downstream rather than being overridden with a
// forced sample that would re-open the tap for every service below. A fresh
// root defaults to sampled; recording into the configured Sink is independent
// of the flag, which only travels in headers.
func (t *Tracer) Start(ctx context.Context, name string, attrs ...Attr) (context.Context, *Span) {
	if ctx == nil {
		panic("xray: nil context.Context passed to Tracer.Start")
	}

	if t == nil || !t.enabled {
		return ctx, nil
	}

	parent := SpanFromContext(ctx)

	traceID := parent.TraceID
	if !traceID.IsValid() {
		traceID = NewTraceID()
	}

	flags := FlagSampled
	if parent.IsValid() {
		flags = parent.Flags
	}

	sc := SpanContext{
		TraceID: traceID,
		SpanID:  NewSpanID(),
		Flags:   flags,
	}

	sp := &Span{
		tracer: t,
		sc:     sc,
		parent: parent.SpanID,
		name:   name,
		start:  time.Now(),
	}
	// The first four attributes land in sp.inline, so a Start with attributes
	// is one allocation: the span itself. Anything past four spills to the
	// heap on the append, and the record's Attrs slice aliases the inline
	// array — which is fine, because every Span method refuses to touch the
	// slice once the span has ended (see Span.mu).
	sp.attrs = sp.inline[:0]
	sp.attrs = append(sp.attrs, attrs...)

	return ContextWithSpanContext(ctx, sc), sp
}

// Span is an active span. Calling methods on a nil *Span is a safe no-op.
type Span struct {
	tracer *Tracer
	sc     SpanContext
	parent SpanID
	name   string
	start  time.Time

	// mu guards err, attrs, and ended. The atomic.Bool that used to hold
	// ended could not cover err and attrs, so a SetError or AddAttrs racing
	// an End was a data race, and an AddAttrs after End quietly rewrote the
	// backing array of the "immutable" SpanRecord already sitting in the
	// sink. The mutex is inline — the span is heap-allocated either way — so
	// this costs no allocation and roughly a nanosecond on the uncontended
	// path.
	mu    sync.Mutex
	ended bool
	err   error

	// inline backs attrs while they fit, keeping Start to one allocation.
	inline [4]Attr
	attrs  []Attr
}

// Context returns the span's SpanContext.
func (s *Span) Context() SpanContext {
	if s == nil {
		return SpanContext{}
	}

	return s.sc
}

// SetError records err on the span. After End, it does nothing.
func (s *Span) SetError(err error) {
	if s == nil || err == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ended {
		return
	}

	s.err = err
}

// AddAttrs appends attributes to the span. Prefer passing attributes once to
// Start or batching into a single AddAttrs call. After End, it does nothing —
// which is what keeps the Attrs slice inside a SpanRecord already delivered
// to a sink immutable.
func (s *Span) AddAttrs(attrs ...Attr) {
	if s == nil || len(attrs) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ended {
		return
	}

	s.attrs = append(s.attrs, attrs...)
}

// End finishes the span and emits its SpanRecord. Safe to call more than
// once. SetError and AddAttrs are ignored once it has returned.
func (s *Span) End() {
	if s == nil {
		return
	}

	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()

		return
	}

	s.ended = true
	err, attrs := s.err, s.attrs
	s.mu.Unlock()

	dur := time.Since(s.start)
	if s.tracer.observer != nil {
		s.tracer.observer(s.name, dur, err)
	}

	if s.tracer.sink != nil {
		var errStr string
		if err != nil {
			errStr = err.Error()
		}

		s.tracer.sink.Record(SpanRecord{
			TraceID:      s.sc.TraceID,
			SpanID:       s.sc.SpanID,
			ParentSpanID: s.parent,
			Name:         s.name,
			Start:        s.start,
			Duration:     dur,
			Err:          errStr,
			Attrs:        attrs,
		})
	}
}
