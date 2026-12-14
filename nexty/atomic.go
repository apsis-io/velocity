package nexty

import "sync/atomic"

// Locker represents an object that can be locked and unlocked.
type Locker interface {
	Lock()
	Unlock()
}

// Atomic type aliases re-exported by nexty so callers never need to import
// standard library sync or sync/atomic directly.
type (
	Bool           = atomic.Bool
	Int32          = atomic.Int32
	Int64          = atomic.Int64
	Uint32         = atomic.Uint32
	Uint64         = atomic.Uint64
	Uintptr        = atomic.Uintptr
	Pointer[T any] = atomic.Pointer[T]
	Value          = atomic.Value
)

func AddInt32(addr *int32, delta int32) (new int32)     { return atomic.AddInt32(addr, delta) }
func AddInt64(addr *int64, delta int64) (new int64)     { return atomic.AddInt64(addr, delta) }
func AddUint32(addr *uint32, delta uint32) (new uint32) { return atomic.AddUint32(addr, delta) }
func AddUint64(addr *uint64, delta uint64) (new uint64) { return atomic.AddUint64(addr, delta) }
func LoadInt32(addr *int32) (val int32)                 { return atomic.LoadInt32(addr) }
func LoadInt64(addr *int64) (val int64)                 { return atomic.LoadInt64(addr) }
func LoadUint32(addr *uint32) (val uint32)              { return atomic.LoadUint32(addr) }
func LoadUint64(addr *uint64) (val uint64)              { return atomic.LoadUint64(addr) }
func StoreInt32(addr *int32, val int32)                 { atomic.StoreInt32(addr, val) }
func StoreInt64(addr *int64, val int64)                 { atomic.StoreInt64(addr, val) }
func StoreUint32(addr *uint32, val uint32)              { atomic.StoreUint32(addr, val) }
func StoreUint64(addr *uint64, val uint64)              { atomic.StoreUint64(addr, val) }
func CompareAndSwapInt32(addr *int32, old, new int32) bool {
	return atomic.CompareAndSwapInt32(addr, old, new)
}
func CompareAndSwapInt64(addr *int64, old, new int64) bool {
	return atomic.CompareAndSwapInt64(addr, old, new)
}
func CompareAndSwapUint32(addr *uint32, old, new uint32) bool {
	return atomic.CompareAndSwapUint32(addr, old, new)
}
func CompareAndSwapUint64(addr *uint64, old, new uint64) bool {
	return atomic.CompareAndSwapUint64(addr, old, new)
}
