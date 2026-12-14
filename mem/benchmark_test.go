package mem_test

import (
	"hash/maphash"
	"io"
	"testing"

	"github.com/apsis-io/velocity/mem"
)

var (
	memBoolSink bool
	memIntSink  int64
	memU64Sink  uint64
)

func BenchmarkRO(b *testing.B) {
	raw := []byte("Content-Type: application/json; charset=utf-8\nX-Req-Id: 987654321\n")
	r := mem.B(raw)
	sep := mem.S("\n")
	colon := mem.S(": ")
	num := mem.B([]byte("987654321"))
	seed := maphash.MakeSeed()

	b.Run("equal", func(b *testing.B) {
		other := mem.S(string(raw))

		b.ReportAllocs()

		for b.Loop() {
			memBoolSink = r.Equal(other)
		}
	})

	b.Run("hash", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			memU64Sink = r.Hash(seed)
		}
	})

	b.Run("cut", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			k, v, ok := mem.Cut(r, colon)
			memBoolSink = ok && k.Len() > 0 && v.Len() > 0
		}
	})

	b.Run("parse-int", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			v, _ := mem.ParseInt(num, 10, 64)
			memIntSink = v
		}
	})

	b.Run("split-seq", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			var n int64
			for part := range mem.SplitSeq(r, sep) {
				n += int64(part.Len())
			}

			memIntSink = n
		}
	})

	b.Run("lines", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			var n int64
			for line := range mem.Lines(r) {
				n += int64(line.Len())
			}

			memIntSink = n
		}
	})

	b.Run("write-to", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			n, _ := r.WriteTo(io.Discard)
			memIntSink = n
		}
	})
}

func BenchmarkRWChunks(b *testing.B) {
	rw := mem.AllocRW(4096)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		var n int64
		for ch := range rw.Chunks(64) {
			n += int64(ch.Len())
		}

		memIntSink = n
	}
}
