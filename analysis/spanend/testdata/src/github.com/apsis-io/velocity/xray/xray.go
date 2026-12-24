// Package xray is a stub of velocity's xray package, standing in for the
// real one the way testdata must: the analyzer matches the import path and
// the receiver name, and the consumer code exercises the real shape.
package xray

import "context"

// Attr is one span attribute.
type Attr struct{ Key, Value string }

// Span is an active span. End is idempotent and every method is nil-safe.
type Span struct{}

// End records the span.
func (s *Span) End() {}

// Context returns the span's identifiers; it does not end the span.
func (s *Span) Context() SpanContext { return SpanContext{} }

// SetError records an error; it does not end the span.
func (s *Span) SetError(err error) {}

// AddAttrs appends attributes; it does not end the span.
func (s *Span) AddAttrs(attrs ...Attr) {}

// SpanContext carries trace identifiers.
type SpanContext struct{}

// Tracer creates spans. Start returns the span as its second result.
type Tracer struct{}

// Start begins a span.
func (t *Tracer) Start(ctx context.Context, name string, attrs ...Attr) (context.Context, *Span) {
	return ctx, &Span{}
}

// NotStart returns the same shape from a receiver the analyzer does not know.
type Other struct{}

func (o *Other) Start(ctx context.Context, name string) (context.Context, *Span) {
	return ctx, &Span{}
}
