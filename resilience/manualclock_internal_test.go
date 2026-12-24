package resilience

import (
	"testing"
	"time"
)

// advanceTo never steps the reading backward: two concurrent Advance or Sleep
// calls compute their targets apart, and the smaller one landing last used to
// rewind the clock past timers already run — Silent for a breaker's OpenFor
// until the state machine applied a transition from a time that had already
// happened. Set is the API for moving backward, and it handles its own path.
func TestManualClockAdvanceToNeverRewinds(t *testing.T) {
	start := time.Unix(0, 0)
	c := NewManualClock(start)

	c.advanceTo(start.Add(100 * time.Millisecond))

	if got := c.Now(); !got.Equal(start.Add(100 * time.Millisecond)) {
		t.Fatalf("now = %v after the first advance", got)
	}

	// The interleaving the race produced: a smaller target landing after a
	// bigger one must leave the reading alone.
	c.advanceTo(start.Add(10 * time.Millisecond))

	if got := c.Now(); !got.Equal(start.Add(100 * time.Millisecond)) {
		t.Fatalf("now rewound to %v by an earlier target", got)
	}
}
