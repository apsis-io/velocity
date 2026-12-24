package resilience

import (
	"math"
	"math/rand/v2"
	"time"
)

// Classifier decides whether an error should be retried. Nil retries all errors.
type Classifier func(error) bool

// Backoff returns the delay before the specified one-based retry attempt.
type Backoff func(attempt int) time.Duration

// ExponentialBackoff returns capped exponential backoff with multiplicative
// jitter in [1-jitter, 1+jitter].
func ExponentialBackoff(base, max time.Duration, jitter float64) (Backoff, error) {
	if base < 0 || max < base || math.IsNaN(jitter) || jitter < 0 || jitter > 1 {
		return nil, &PolicyError{Cause: ErrInvalidBackoff}
	}

	return func(attempt int) time.Duration {
		if attempt < 1 {
			return 0
		}

		shift := attempt - 1

		delay := base
		if shift >= 63 || delay > max>>shift {
			delay = max
		} else {
			delay <<= shift
			if delay > max {
				delay = max
			}
		}

		if jitter == 0 || delay == 0 {
			return delay
		}

		factor := 1 + (rand.Float64()*2-1)*jitter

		// Compare in float64 before converting: at delay == max the product
		// can reach 2^63, and where ARM64 saturates that conversion to
		// MaxInt64, amd64's CVTTSD2SI produces MinInt64 — a negative duration
		// that slips past a Duration-typed ceiling check as an instant sleep.
		scaled := math.Round(float64(delay) * factor)
		if scaled >= float64(max) {
			return max
		}

		return time.Duration(scaled)
	}, nil
}
