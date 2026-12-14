//go:build nexty_spin && !amd64 && !arm64

package nexty

// Other architectures use the bounded loop's atomic loads as polling points.
func spinPause() {}
