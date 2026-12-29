//lint:file-ignore SA2001 lock/unlock microbenchmarks intentionally use empty critical sections

package nexty

import (
	"sync"
	"sync/atomic"
	"testing"
)

//nolint:staticcheck // SA2001: lock/unlock microbenchmarks intentionally use empty critical sections
func BenchmarkRWMutex(b *testing.B) {
	b.Run("Nexty/RLockUncontended", func(b *testing.B) {
		var rw RWMutex

		b.ReportAllocs()

		for b.Loop() {
			rw.RLock()
			rw.RUnlock()
		}
	})
	b.Run("Stdlib/RLockUncontended", func(b *testing.B) {
		var rw sync.RWMutex

		b.ReportAllocs()

		for b.Loop() {
			rw.RLock()
			rw.RUnlock()
		}
	})
	b.Run("Nexty/LockUncontended", func(b *testing.B) {
		var rw RWMutex

		b.ReportAllocs()

		for b.Loop() {
			rw.Lock()
			rw.Unlock()
		}
	})
	b.Run("Stdlib/LockUncontended", func(b *testing.B) {
		var rw sync.RWMutex

		b.ReportAllocs()

		for b.Loop() {
			rw.Lock()
			rw.Unlock()
		}
	})
	b.Run("Nexty/RLockParallel", func(b *testing.B) {
		var rw RWMutex

		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				rw.RLock()
				rw.RUnlock()
			}
		})
	})
	b.Run("Stdlib/RLockParallel", func(b *testing.B) {
		var rw sync.RWMutex

		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				rw.RLock()
				rw.RUnlock()
			}
		})
	})
	b.Run("Nexty/LockParallel", func(b *testing.B) {
		var rw RWMutex

		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				rw.Lock()
				rw.Unlock()
			}
		})
	})
	b.Run("Stdlib/LockParallel", func(b *testing.B) {
		var rw sync.RWMutex

		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				rw.Lock()
				rw.Unlock()
			}
		})
	})
	b.Run("Nexty/Mixed90Read10Write", func(b *testing.B) {
		var rw RWMutex

		var id atomic.Uint64

		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			isWriter := id.Add(1)%10 == 0
			for pb.Next() {
				if isWriter {
					rw.Lock()
					rw.Unlock()
				} else {
					rw.RLock()
					rw.RUnlock()
				}
			}
		})
	})
	b.Run("Stdlib/Mixed90Read10Write", func(b *testing.B) {
		var rw sync.RWMutex

		var id atomic.Uint64

		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			isWriter := id.Add(1)%10 == 0
			for pb.Next() {
				if isWriter {
					rw.Lock()
					rw.Unlock()
				} else {
					rw.RLock()
					rw.RUnlock()
				}
			}
		})
	})
}
