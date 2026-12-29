//go:build nexty_spin

package nexty

import "runtime"

func (l *lockState) spin() bool {
	if runtime.GOMAXPROCS(0) <= 1 {
		return false
	}
	for range 16 {
		if l.tryLock() {
			return true
		}
		spinPause()
	}
	return false
}

func (rw *RWMutex) spinLock() bool {
	if runtime.GOMAXPROCS(0) <= 1 {
		return false
	}

	for range 16 {
		if rw.TryLock() {
			return true
		}

		spinPause()
	}

	return false
}
