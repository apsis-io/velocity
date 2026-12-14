package nexty

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestOnce(t *testing.T) {
	var (
		once  Once
		calls atomic.Int32
	)

	const n = 32

	var wg WaitGroup
	for range n {
		wg.Go(func() {
			once.Do(func() {
				calls.Add(1)
			})
		})
	}

	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 call, got %d", got)
	}

	if !once.Done() {
		t.Fatal("expected once.Done() to be true")
	}
}

func TestOnceDoContext(t *testing.T) {
	var once Once

	started := make(chan struct{})
	release := make(chan struct{})

	go func() {
		once.Do(func() {
			close(started)
			<-release
		})
	}()

	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	err := once.DoContext(ctx, func() {
		t.Error("follower should not execute f")
	})
	if err != context.DeadlineExceeded {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	close(release)

	if err := once.DoContext(context.Background(), func() {}); err != nil {
		t.Fatalf("expected nil after completion, got %v", err)
	}
}

func TestOnceValueAndValues(t *testing.T) {
	var calls atomic.Int32

	getVal := OnceValue(func() int {
		return int(calls.Add(1)) * 42
	})

	for range 10 {
		if got := getVal(); got != 42 {
			t.Fatalf("OnceValue = %d, want 42", got)
		}
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("OnceValue called f %d times", got)
	}

	var calls2 atomic.Int32

	getPair := OnceValues(func() (string, int) {
		c := int(calls2.Add(1))
		return "ok", c
	})
	for range 10 {
		s, n := getPair()
		if s != "ok" || n != 1 {
			t.Fatalf("OnceValues = (%q, %d), want (\"ok\", 1)", s, n)
		}
	}
}
