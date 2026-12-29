//go:build !nexty_spin

package nexty

func (l *lockState) spin() bool { return false }

func (rw *RWMutex) spinLock() bool { return false }
